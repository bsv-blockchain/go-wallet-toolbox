package storage_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestJSONRPCCompareAndSetActive(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	provider := given.Provider().GORM()
	stop := given.StartedRPCServerFor(provider)
	defer stop()

	read := func(user testusers.User) wdk.TableUser {
		t.Helper()
		state, err := provider.FindOrInsertUser(t.Context(), user.IdentityKey(t))
		require.NoError(t, err)
		require.False(t, state.IsNew)
		return state.User
	}
	a, b := read(testusers.Alice), read(testusers.Bob)
	auth := wdk.AuthID{IdentityKey: a.IdentityKey, UserID: &a.UserID}
	current := a.ActiveStorage
	target := testusers.Bob.IdentityKey(t)
	require.NotEqual(t, current, target)
	change := func(actor testusers.User, auth wdk.AuthID, expected, target string) jsonRPCResponse {
		t.Helper()
		return callJSONRPC(t, given.ServerURL(), actor, "compareAndSetActive", []any{auth, expected, target})
	}
	expect := func(auth wdk.AuthID, expected, target, result string) {
		t.Helper()
		reply := change(testusers.Alice, auth, expected, target)
		require.Nil(t, reply.Error)
		require.Equal(t, result, string(reply.Result))
	}

	// The destination may already select itself after merging conflicting primaries.
	// A successful conditional activation still writes a fresh selection timestamp.
	expect(auth, current, current, "true")
	require.True(t, read(testusers.Alice).UpdatedAt.After(a.UpdatedAt))
	require.NotNil(t, change(testusers.Bob, auth, current, target).Error)
	require.NotNil(t, change(testusers.Alice, wdk.AuthID{IdentityKey: a.IdentityKey}, current, target).Error)
	require.NotNil(t, change(testusers.Alice, auth, current, "").Error)
	expect(wdk.AuthID{IdentityKey: a.IdentityKey, UserID: &b.UserID}, b.ActiveStorage, target, "false")
	expect(auth, strings.ToUpper(current), target, "false")
	require.Equal(t, current, read(testusers.Alice).ActiveStorage)
	expect(auth, current, target, "true")
	winner := read(testusers.Alice)
	expect(auth, current, target, "false")
	require.Equal(t, winner, read(testusers.Alice))
	// A delayed request must not replace a different selection.
	expect(auth, current, current, "false")
	require.Equal(t, target, read(testusers.Alice).ActiveStorage)
	require.Equal(t, b, read(testusers.Bob))
}

// The owner check belongs in the UPDATE as well as in the RPC layer.
func TestCompareAndSetActiveRace(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	provider := given.Provider().GORM()
	auth := testusers.Alice.AuthID()
	original := given.StorageIdentityKey()
	wrongOwner := auth
	wrongOwner.IdentityKey = strings.ToUpper(auth.IdentityKey)
	ok, err := provider.CompareAndSetActive(t.Context(), wrongOwner, original, "foreign")
	require.NoError(t, err)
	require.False(t, ok)

	type result struct {
		target  string
		changed bool
		err     error
	}
	done := make(chan result, 2)
	start := make(chan struct{})
	for _, target := range []string{"primary-a", "primary-b"} {
		go func() {
			<-start
			changed, updateErr := provider.CompareAndSetActive(t.Context(), auth, original, target)
			done <- result{target, changed, updateErr}
		}()
	}
	close(start)
	first, second := <-done, <-done
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.NotEqual(t, first.changed, second.changed)
	winner := first.target
	if !first.changed {
		winner = second.target
	}
	user, err := provider.FindOrInsertUser(t.Context(), auth.IdentityKey)
	require.NoError(t, err)
	require.Equal(t, winner, user.User.ActiveStorage)
}

// An older custom provider must not receive an unconditional write when
// the client needs a conditional result or a count from the same update.
func TestJSONRPCUnsupportedStorageExtensions(t *testing.T) {
	given, cleanup := testabilities.Given(t)
	defer cleanup()
	mock := given.MockProvider()
	stop := given.StartedRPCServerFor(mock)
	defer stop()
	user := testusers.Alice
	auth := user.AuthID()
	// No expectations: any mutation or user creation fails this test.
	capabilities := callJSONRPC(t, given.ServerURL(), user, "getCapabilities", []any{})
	require.Nil(t, capabilities.Error)
	require.JSONEq(t, "{}", string(capabilities.Result))
	for method, args := range map[string][]any{
		"compareAndSetActive":   {auth, "primary-a", "primary-b"},
		"relinquishCertificate": {auth, wdk.RelinquishCertificateArgs{}},
	} {
		reply := callJSONRPC(t, given.ServerURL(), user, method, args)
		require.NotNil(t, reply.Error)
	}
}
