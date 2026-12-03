package cluster

import (
	"context"
	"errors"
	"testing"
	"time"

	sdktypes "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	mtypes "pkg.akt.dev/go/node/market/v1"
	"pkg.akt.dev/go/testutil"
)

type scaffold struct {
	service *hostnameService
	ctx     context.Context
	cancel  context.CancelFunc
}

const testWait = time.Second * time.Duration(15)

func makeHostnameScaffold(t *testing.T, blockedHostnames []string) *scaffold {
	// Create a context with no more than 15 seconds of wait here. Tests should not
	// take that long to run
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	svc, err := newHostnameService(ctx, Config{BlockedHostnames: blockedHostnames}, nil)
	require.NoError(t, err)

	v := &scaffold{
		service: svc,
		ctx:     ctx,
		cancel:  cancel,
	}

	return v
}

func TestBlockedHostname(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"foobar.com", "bobsdefi.com"})

	ownerAddr := testutil.AccAddress(t)
	err := s.service.CanReserveHostnames([]string{"foobar.com", "other.org"}, ownerAddr)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrHostnameNotAllowed))
	require.Regexp(t, "^.*blocked by this provider.*$", err.Error())

	s.cancel()
	select {
	case <-s.service.lc.Done():

	case <-time.After(testWait):
		t.Fatal("timed out waiting for service shutdown")
	}
}

func TestBlockedDomain(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"foobar.com", ".bobsdefi.com"})

	ownerAddr := testutil.AccAddress(t)
	err := s.service.CanReserveHostnames([]string{"accounts.bobsdefi.com"}, ownerAddr)

	require.Error(t, err)
	require.True(t, errors.Is(err, ErrHostnameNotAllowed))
	require.Regexp(t, "^.*blocked by this provider.*$", err.Error())

	s.cancel()
	select {
	case <-s.service.lc.Done():

	case <-time.After(testWait):
		t.Fatal("timed out waiting for service shutdown")
	}
}

func TestReserveMoreHostnamesSameDeployment(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"foobar.com", ".bobsdefi.com"})

	leaseID := testutil.LeaseID(t)
	result, err := s.service.ReserveHostnames(s.ctx, []string{"meow.com", "kittens.com"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	result, err = s.service.ReserveHostnames(s.ctx, []string{"kittens.com", "meow.com", "cats.com"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0) // Not withheld because it's the same lease

	secondLeaseID := testutil.LeaseID(t)
	secondLeaseID.Owner = leaseID.Owner
	result, err = s.service.ReserveHostnames(s.ctx, []string{"dogs.com", "meow.com", "ferrets.com"}, secondLeaseID)
	require.NoError(t, err)
	require.Len(t, result, 1) // Withheld because it's the same owner but a different lease
	require.Equal(t, result[0], "meow.com")

	s.cancel()

	select {
	case <-s.service.lc.Done():
	case <-time.After(testWait):
		t.Fatal("timed out waiting for service shutdown")
	}
}

func TestReserveAndReleaseDomain(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"foobar.com", ".bobsdefi.com"})

	leaseID := testutil.LeaseID(t)
	result, err := s.service.ReserveHostnames(s.ctx, []string{"meow.com", "kittens.com"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	secondLeaseID := testutil.LeaseID(t)
	result, err = s.service.ReserveHostnames(s.ctx, []string{"KITTENS.com"}, secondLeaseID)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrHostnameNotAllowed))
	require.Nil(t, result)

	err = s.service.ReleaseHostnames(leaseID)
	require.NoError(t, err)

	result, err = s.service.ReserveHostnames(s.ctx, []string{"KITTENS.com"}, secondLeaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	s.cancel()

	select {
	case <-s.service.lc.Done():
	case <-time.After(testWait):
		t.Fatal("timed out waiting for service shutdown")
	}
}

// The kube client reserves the hostname of a ProviderHost whose owner cannot be recovered for the
// all-zero address (AllHostnames). The service must start with that reservation and deny the
// hostname to every tenant rather than treat it as available.
func TestStartupReservationForNoTenantDeniesEveryTenant(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	noTenant := mtypes.LeaseID{
		Owner:    sdktypes.AccAddress(make([]byte, 20)).String(),
		DSeq:     1,
		GSeq:     1,
		OSeq:     1,
		Provider: testutil.AccAddress(t).String(),
	}

	svc, err := newHostnameService(ctx, Config{}, map[string]mtypes.LeaseID{"damaged.example.com": noTenant})
	require.NoError(t, err)

	_, err = svc.ReserveHostnames(ctx, []string{"damaged.example.com"}, testutil.LeaseID(t))
	require.ErrorIs(t, err, ErrHostnameNotAllowed)

	cancel()

	select {
	case <-svc.lc.Done():
	case <-time.After(testWait):
		t.Fatal("timed out waiting for service shutdown")
	}
}

func TestReserveAndReserve(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"foobar.com", ".bobsdefi.com"})

	leaseID := testutil.LeaseID(t)
	result, err := s.service.ReserveHostnames(s.ctx, []string{"meow.com", "kittens.com"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	secondLeaseID := testutil.LeaseID(t)
	result, err = s.service.ReserveHostnames(s.ctx, []string{"kittens.com"}, secondLeaseID)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrHostnameNotAllowed))
	require.Nil(t, result)

	// The first deployment changes. It is no longer using the hostname 'kittens.com'
	// so it gets dropped
	result, err = s.service.ReserveHostnames(s.ctx, []string{"meow.com"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	result, err = s.service.ReserveHostnames(s.ctx, []string{"KITTENS.com"}, secondLeaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	s.cancel()

	select {
	case <-s.service.lc.Done():
	case <-time.After(testWait):
		t.Fatal("timed out waiting for service shutdown")
	}
}

func TestPrepareHostnamesForTransfer(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"challenger.com"})
	defer s.cancel()

	leaseID := testutil.LeaseID(t)
	result, err := s.service.ReserveHostnames(s.ctx, []string{"meow.com", "kittens.org"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	secondLeaseID := testutil.LeaseID(t)
	secondLeaseID.Owner = leaseID.Owner // Same owner, different leases
	err = s.service.PrepareHostnamesForTransfer(s.ctx, []string{"kittens.org"}, secondLeaseID, nil)
	require.NoError(t, err)
}

func TestPrepareHostnamesForTransferSameLease(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"challenger.com"})
	defer s.cancel()

	leaseID := testutil.LeaseID(t)
	result, err := s.service.ReserveHostnames(s.ctx, []string{"meow.com", "kittens.org"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	err = s.service.PrepareHostnamesForTransfer(s.ctx, []string{"kittens.org"}, leaseID, nil) // Same lease
	require.NoError(t, err)
}

func TestPrepareHostnamesForTransferDifferentOwner(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"challenger.com"})
	defer s.cancel()

	leaseID := testutil.LeaseID(t)
	result, err := s.service.ReserveHostnames(s.ctx, []string{"meow.com", "kittens.org"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	secondLeaseID := testutil.LeaseID(t) // Different owner
	err = s.service.PrepareHostnamesForTransfer(s.ctx, []string{"kittens.org"}, secondLeaseID, nil)
	require.Error(t, err)
	require.Regexp(t, `^.*host "kittens.org" in use.*$`, err)
}

func TestPrepareHostnamesForTransferNotReserved(t *testing.T) {
	s := makeHostnameScaffold(t, []string{"challenger.com"})
	defer s.cancel()

	leaseID := testutil.LeaseID(t)
	result, err := s.service.ReserveHostnames(s.ctx, []string{"meow.com", "kittens.org"}, leaseID)
	require.NoError(t, err)
	require.Len(t, result, 0)

	secondLeaseID := testutil.LeaseID(t)
	secondLeaseID.Owner = leaseID.Owner                                                          // Same owner, different leases
	err = s.service.PrepareHostnamesForTransfer(s.ctx, []string{"pets.com"}, secondLeaseID, nil) // unreserved hostname
	require.NoError(t, err)
}
