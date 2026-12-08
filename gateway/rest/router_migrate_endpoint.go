package rest

import (
	"encoding/json"
	"fmt"
	"net/http"

	"cosmossdk.io/log"
	dtypes "pkg.akt.dev/go/node/deployment/v1"
	mtypes "pkg.akt.dev/go/node/market/v1"
	ajwt "pkg.akt.dev/go/util/jwt"

	manifest "pkg.akt.dev/go/manifest/v2beta3"

	"github.com/akash-network/provider/cluster"
	clusterutil "github.com/akash-network/provider/cluster/util"
	"github.com/akash-network/provider/pkg/apis/akash.network/v2beta2"
	"github.com/akash-network/provider/utils/httperror"
)

type endpointMigrateRequestBody struct {
	EndpointsToMigrate []string `json:"endpoints_to_migrate"`
	DestinationDSeq    uint64   `json:"destination_dseq"`
	DestinationGSeq    uint32   `json:"destination_gseq"`
}

type serviceExposeWithName struct {
	expose      v2beta2.ManifestServiceExpose
	serviceName string
	proto       manifest.ServiceProtocol
}

func migrateEndpointHandler(log log.Logger, clusterService cluster.Service, client cluster.Client) http.HandlerFunc {
	return func(rw http.ResponseWriter, req *http.Request) {
		body := endpointMigrateRequestBody{}
		dec := json.NewDecoder(req.Body)
		err := dec.Decode(&body)
		defer func() {
			_ = req.Body.Close()
		}()

		if err != nil {
			rw.WriteHeader(http.StatusUnprocessableEntity)
			return
		}

		if len(body.EndpointsToMigrate) == 0 {
			log.Error("no endpoints indicated for migration")
			rw.WriteHeader(http.StatusBadRequest)
			return
		}

		owner := requestOwner(req)
		claims := requestClaims(req)
		did := dtypes.DeploymentID{
			Owner: owner.String(),
			DSeq:  body.DestinationDSeq,
		}
		if !claims.AuthorizeDeploymentIDForPermissionScope(did, requestProvider(req), ajwt.PermissionScopeIPMigrate) {
			DefaultErrorHandler(rw, req, httperror.ErrUnauthorized)
			return
		}
		gid := dtypes.GroupID{Owner: owner.String(), DSeq: body.DestinationDSeq, GSeq: body.DestinationGSeq}

		found, leaseID, mgroup, err := clusterService.FindActiveLease(req.Context(),
			owner,
			body.DestinationDSeq,
			body.DestinationGSeq)

		if err != nil {
			log.Error("failed checking if destination deployment exists", "gid", gid, "err", err)
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}

		if !found {
			log.Info("destination deployment does not exist", "gid", gid)
			http.Error(rw, "destination deployment does not exist", http.StatusBadRequest)
			return
		}
		if !claims.AuthorizeLeaseIDForPermissionScope(leaseID, ajwt.PermissionScopeIPMigrate) {
			DefaultErrorHandler(rw, req, httperror.ErrUnauthorized)
			return
		}

		log := log.With("lid", leaseID)

		neededEndpoints := make(map[string]struct{})
		for _, name := range body.EndpointsToMigrate {
			neededEndpoints[name] = struct{}{}
		}

		// verify that the destination leases can use the requested endpoints
		endpointsInDestination := make(map[string]struct{})
		var servicesToMigrate []serviceExposeWithName
		for _, service := range mgroup.Services {
			for _, expose := range service.Expose {
				if !expose.Global || len(expose.IP) == 0 {
					continue
				}
				endpointsInDestination[expose.IP] = struct{}{}

				if _, isRequested := neededEndpoints[expose.IP]; !isRequested {
					continue
				}

				entry := serviceExposeWithName{
					expose:      expose,
					serviceName: service.Name,
				}
				// Pre-parse this before any changes are made
				entry.proto, err = manifest.ParseServiceProtocol(expose.Proto)
				if err != nil {
					log.Error("could not parse protocol from service expose", "err", err)
					rw.WriteHeader(http.StatusInternalServerError)
					return
				}
				servicesToMigrate = append(servicesToMigrate, entry)
			}
		}

		for _, endpointName := range body.EndpointsToMigrate {
			_, exists := endpointsInDestination[endpointName]
			if !exists {
				msg := fmt.Sprintf("the endpoint %q does not exist in the destination deployment", endpointName)
				http.Error(rw, msg, http.StatusBadRequest)
				return
			}
		}

		sources := make([]*mtypes.LeaseID, len(servicesToMigrate))
		if claims.Leases.Access == ajwt.AccessTypeGranular {
			leases, err := client.LeaseIDs(req.Context())
			if err != nil {
				writeClusterError(rw, err)
				return
			}
			for _, source := range leases {
				if source.Owner != owner.String() {
					continue
				}
				endpoints, err := client.GetDeclaredIPs(req.Context(), source)
				if err != nil {
					writeClusterError(rw, err)
					return
				}
				for _, endpoint := range endpoints {
					for i, serviceExpose := range servicesToMigrate {
						if endpoint.SharingKey != clusterutil.MakeIPSharingKey(leaseID, serviceExpose.expose.IP) ||
							endpoint.ExternalPort != uint32(serviceExpose.expose.DetermineExposedExternalPort()) {
							continue
						}
						sourceID, err := endpoint.LeaseID.FromCRD()
						if err != nil || !claims.AuthorizeLeaseIDForPermissionScope(sourceID, ajwt.PermissionScopeIPMigrate) {
							DefaultErrorHandler(rw, req, httperror.ErrUnauthorized)
							return
						}
						if endpoint.Protocol == serviceExpose.proto.ToString() {
							sources[i] = &sourceID
						}
					}
				}
			}
			for _, source := range sources {
				if source == nil {
					DefaultErrorHandler(rw, req, httperror.ErrUnauthorized)
					return
				}
			}
		}

		for i, serviceExpose := range servicesToMigrate {
			externalPort := serviceExpose.expose.DetermineExposedExternalPort()
			sharingKey := clusterutil.MakeIPSharingKey(leaseID, serviceExpose.expose.IP)
			err = client.DeclareIP(req.Context(),
				leaseID,
				serviceExpose.serviceName,
				uint32(serviceExpose.expose.Port),
				uint32(externalPort),
				serviceExpose.proto,
				sharingKey,
				true,
				sources[i])

			if err != nil {
				log.Error("could not re-declare IP as part of endpoint migration", "err", err)
				writeClusterError(rw, err)
				return
			}
		}

		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusOK)
		result := make(map[string]interface{})
		result["transferred"] = body.EndpointsToMigrate
		writeJSON(log, rw, result)

	}
}
