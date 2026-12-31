package storage_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/internal/fixtures/testusers"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage/internal/testabilities"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk/primitives"
)

func TestRelinquishCertificateReceipt(t *testing.T) {
	for _, protocol := range []string{"jsonrpc", "v1"} {
		t.Run(protocol, func(t *testing.T) {
			given, _, cleanup := testabilities.NewSync(t)
			defer cleanup()
			provider := given.Provider().GORM()
			user := testusers.Alice
			auth := user.AuthID()
			id, err := provider.InsertCertificateAuth(t.Context(), auth, fixtures.DefaultInsertCertAuth(user.ID, primitives.PubKeyHex(user.PubKey(t))))
			require.NoError(t, err)
			stop := given.StartedRPCServerFor(provider)
			defer stop()
			args := wdk.RelinquishCertificateArgs{Type: fixtures.TypeField, SerialNumber: fixtures.SerialNumber, Certifier: fixtures.Certifier}

			var result string
			if protocol == "jsonrpc" {
				foreign := callJSONRPC(t, given.ServerURL(), testusers.Bob, "relinquishCertificate", []any{auth, args})
				require.NotNil(t, foreign.Error)
				response := callJSONRPC(t, given.ServerURL(), user, "relinquishCertificate", []any{auth, args})
				require.Nil(t, response.Error)
				result = string(response.Result)
			} else {
				client, closeClient := given.V1ClientForUser(user)
				defer closeClient()
				require.NoError(t, client.RelinquishCertificate(t.Context(), auth, args))
			}

			chunk, err := provider.GetSyncChunk(t.Context(), given.RequestSyncChunk(user).Args())
			require.NoError(t, err)
			require.Len(t, chunk.Certificates, 1)
			require.Equal(t, id, chunk.Certificates[0].CertificateID)
			require.True(t, chunk.Certificates[0].IsDeleted)
			if protocol == "jsonrpc" {
				require.Equal(t, "1", result)
				replay := callJSONRPC(t, given.ServerURL(), user, "relinquishCertificate", []any{auth, args})
				require.NotNil(t, replay.Error)
				require.NotEqual(t, "1", string(replay.Result))
			}
		})
	}
}
