package services_test

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services"
)

func TestBroadcastStatusEventsAvailable(t *testing.T) {
	tests := map[string]struct {
		arcade bool
		token  string
		want   bool
	}{
		"arcade off":              {arcade: false, token: "token", want: false},
		"arcade on, no token":     {arcade: true, token: "", want: false},
		"arcade on, with a token": {arcade: true, token: "token", want: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// given:
			cfg := defs.DefaultServicesConfig(defs.NetworkMainnet)
			cfg.Arcade.Enabled = tc.arcade
			cfg.Arcade.CallbackToken = tc.token

			// when:
			got := services.New(slog.New(slog.DiscardHandler), cfg).BroadcastStatusEventsAvailable()

			// then:
			assert.Equal(t, tc.want, got)
		})
	}
}
