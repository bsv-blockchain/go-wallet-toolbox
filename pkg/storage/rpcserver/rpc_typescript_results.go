package rpcserver

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type conditionalPrimaryWriter interface {
	CompareAndSetActive(context.Context, wdk.AuthID, string, string) (bool, error)
}

type certificateWriter interface {
	RelinquishCertificateCount(context.Context, wdk.AuthID, wdk.RelinquishCertificateArgs) (int64, error)
}

// TypeScriptRPCStorageProvider exposes affected rows on the legacy JSON-RPC
// wire while the Go provider and REST client keep their error-only methods.
type TypeScriptRPCStorageProvider struct{ *RPCStorageProvider }

// NewTypeScriptRPCStorageProvider adds the typed responses used by TypeScript clients.
func NewTypeScriptRPCStorageProvider(logger *slog.Logger, provider wdk.WalletStorageProvider) *TypeScriptRPCStorageProvider {
	return &TypeScriptRPCStorageProvider{NewRPCStorageProvider(logger, provider)}
}

// RelinquishCertificate returns the number of tombstones written by this request.
func (p *TypeScriptRPCStorageProvider) RelinquishCertificate(ctx context.Context, auth wdk.AuthID, args wdk.RelinquishCertificateArgs) (int64, error) {
	if err := p.verifyAuthID(ctx, auth); err != nil {
		return 0, err
	}
	writer, ok := p.localProvider.(certificateWriter)
	if !ok {
		return 0, fmt.Errorf("certificate writer cannot report affected rows")
	}
	if err := p.ensureUserID(ctx, &auth); err != nil {
		return 0, err
	}
	count, err := writer.RelinquishCertificateCount(ctx, auth, args)
	if err != nil {
		return 0, fmt.Errorf("certificate update failed: %w", err)
	}
	if count != 1 {
		return 0, fmt.Errorf("expected exactly one certificate update, got %d", count)
	}
	return count, nil
}

// GetCapabilities opts into no parallel or journal extensions. Older servers
// returned method-not-found and the TypeScript client chose this same path.
func (p *TypeScriptRPCStorageProvider) GetCapabilities(ctx context.Context) (struct{}, error) {
	return struct{}{}, p.verifyAuthenticated(ctx)
}

// CompareAndSetActive handles conditional legacy switches from TypeScript.
// Never substitute SetActive: a competing device may have changed the selection.
func (p *TypeScriptRPCStorageProvider) CompareAndSetActive(ctx context.Context, auth wdk.AuthID, expected, target string) (bool, error) {
	if err := p.verifyAuthID(ctx, auth); err != nil {
		return false, err
	}
	writer, ok := p.localProvider.(conditionalPrimaryWriter)
	if !ok {
		return false, fmt.Errorf("provider does not support conditional primary selection")
	}
	// Preserve the original user ID. Rebinding it could select a recreated user.
	changed, err := writer.CompareAndSetActive(ctx, auth, expected, target)
	if err != nil {
		return false, fmt.Errorf("conditional primary selection failed: %w", err)
	}
	return changed, nil
}
