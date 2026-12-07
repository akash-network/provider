package rest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"cosmossdk.io/log"
	dtypes "pkg.akt.dev/go/node/deployment/v1"
	mtypes "pkg.akt.dev/go/node/market/v1"
	ajwt "pkg.akt.dev/go/util/jwt"

	"github.com/akash-network/provider/cluster"
	clustertypes "github.com/akash-network/provider/cluster/types/v1beta3"
	"github.com/akash-network/provider/utils/httperror"
)

type migrateRequestBody struct {
	HostnamesToMigrate []string `json:"hostnames_to_migrate"`
	DestinationDSeq    uint64   `json:"destination_dseq"`
	DestinationGSeq    uint32   `json:"destination_gseq"`
}

func migrateHandler(log log.Logger, hostnameService clustertypes.HostnameServiceClient, clusterService cluster.Service, client cluster.ReadClient) http.HandlerFunc {
	return func(rw http.ResponseWriter, req *http.Request) {
		body := migrateRequestBody{}
		dec := json.NewDecoder(req.Body)
		err := dec.Decode(&body)
		defer func() {
			_ = req.Body.Close()
		}()

		if err != nil {
			log.Error("could not read request body as json", "err", err)
			rw.WriteHeader(http.StatusUnprocessableEntity)
			return
		}

		if len(body.HostnamesToMigrate) == 0 {
			log.Error("no hostnames indicated for migration")
			rw.WriteHeader(http.StatusBadRequest)
			return
		}

		seenHostnames := make(map[string]struct{}, len(body.HostnamesToMigrate))
		uniqueHostnames := make([]string, 0, len(body.HostnamesToMigrate))
		for _, hostname := range body.HostnamesToMigrate {
			if _, seen := seenHostnames[hostname]; seen {
				continue
			}
			seenHostnames[hostname] = struct{}{}
			uniqueHostnames = append(uniqueHostnames, hostname)
		}
		body.HostnamesToMigrate = uniqueHostnames

		owner := requestOwner(req)
		claims := requestClaims(req)
		did := dtypes.DeploymentID{
			Owner: owner.String(),
			DSeq:  body.DestinationDSeq,
		}
		if !claims.AuthorizeDeploymentIDForPermissionScope(did, requestProvider(req), ajwt.PermissionScopeHostnameMigrate) {
			DefaultErrorHandler(rw, req, httperror.ErrUnauthorized)
			return
		}
		gid := dtypes.GroupID{Owner: owner.String(), DSeq: body.DestinationDSeq, GSeq: body.DestinationGSeq}

		// Make sure this hostname can be taken
		// make sure destination deployment actually exists
		found, leaseID, mgroup, err := clusterService.FindActiveLease(req.Context(), owner, body.DestinationDSeq, body.DestinationGSeq)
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
		if !claims.AuthorizeLeaseIDForPermissionScope(leaseID, ajwt.PermissionScopeHostnameMigrate) {
			DefaultErrorHandler(rw, req, httperror.ErrUnauthorized)
			return
		}

		log := log.With("lid", leaseID)

		hostnameToServiceName := make(map[string]string)
		hostnameToExternalPort := make(map[string]uint32)

		// check that the destination leases can actually use the requested hostnames
		// for a hostname to be migrated it must be declared in the SDL
		for _, service := range mgroup.Services {
			for _, expose := range service.Expose {
				for _, host := range expose.Hosts {
					hostnameToServiceName[host] = service.Name
					port := uint32(expose.ExternalPort)
					if port == 0 {
						port = uint32(expose.Port)
					}
					hostnameToExternalPort[host] = port
				}
			}
		}

		for _, hostname := range body.HostnamesToMigrate {
			_, inUse := hostnameToServiceName[hostname]
			if !inUse {
				msg := fmt.Sprintf("the hostname %q is not used by this deployment", hostname)
				http.Error(rw, msg, http.StatusBadRequest)
				return
			}
		}

		var sources map[string]mtypes.LeaseID
		if claims.Leases.Access == ajwt.AccessTypeGranular {
			sources = make(map[string]mtypes.LeaseID, len(body.HostnamesToMigrate))
			hostnames, err := client.AllHostnames(req.Context())
			if err != nil {
				writeClusterError(rw, err)
				return
			}
			pending := make(map[string]struct{}, len(body.HostnamesToMigrate))
			for _, hostname := range body.HostnamesToMigrate {
				pending[hostname] = struct{}{}
			}
			for _, hostname := range hostnames {
				if !slices.Contains(body.HostnamesToMigrate, hostname.Hostname) {
					continue
				}
				if !claims.AuthorizeLeaseIDForPermissionScope(hostname.ID, ajwt.PermissionScopeHostnameMigrate) {
					DefaultErrorHandler(rw, req, httperror.ErrUnauthorized)
					return
				}
				sources[hostname.Hostname] = hostname.ID
				delete(pending, hostname.Hostname)
			}
			if len(pending) != 0 {
				DefaultErrorHandler(rw, req, httperror.ErrUnauthorized)
				return
			}
		}

		// Authorize the entire batch before changing hostname reservations.
		log.Debug("preparing migration of hostnames", "count", len(body.HostnamesToMigrate))
		if err = hostnameService.PrepareHostnamesForTransfer(req.Context(), body.HostnamesToMigrate, leaseID, sources); err != nil {
			if errors.Is(err, cluster.ErrHostnameNotAllowed) {
				log.Info("hostname not allowed", "err", err)
				http.Error(rw, err.Error(), http.StatusBadRequest)
				return
			}

			log.Error("failed preparing hostnames for transfer", "err", err)
			writeClusterError(rw, err)
			return
		}

		// Update the CRDs now
		log.Debug("transferring hostnames", "count", len(body.HostnamesToMigrate))

		// Migrate the hostnames
		for _, hostname := range body.HostnamesToMigrate {
			serviceName := hostnameToServiceName[hostname]
			externalPort := hostnameToExternalPort[hostname]
			var source *mtypes.LeaseID
			if id, ok := sources[hostname]; ok {
				source = &id
			}
			err = clusterService.TransferHostname(req.Context(), leaseID, hostname, serviceName, externalPort, source)
			if err != nil {
				log.Error("failed starting transfer of hostnames", "err", err)
				// This errors halts the transfer and returns immediately to the client.
				// If the error is transient the client can fix this by just submitting the same request again
				msg := &strings.Builder{}
				_, _ = fmt.Fprintf(msg, "failed transferring %q: %s", hostname, err.Error())
				http.Error(rw, msg.String(), httperror.StatusCodeFrom(clusterErrorToHTTP(err)))
				return
			}
		}

		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusOK)
		result := make(map[string]interface{})
		result["transferred"] = body.HostnamesToMigrate
		writeJSON(log, rw, result)
	}

}
