package store

import (
	"context"
	"fmt"

	"github.com/octobocto/drivechain-esplora/internal/chain"
)

// WithdrawalOutput is one unspent output that pays out to the mainchain.
type WithdrawalOutput struct {
	OutPoint chain.OutPoint
	Address  chain.Address
}

// UnspentWithdrawals lists every unspent withdrawal output.
func (s *Store) UnspentWithdrawals(ctx context.Context) ([]WithdrawalOutput, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT outpoint, address FROM outputs
		 WHERE content_type = 'withdrawal' AND spent_source IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("read unspent withdrawals: %w", err)
	}
	defer rows.Close()

	var out []WithdrawalOutput
	for rows.Next() {
		var key, address []byte
		if err := rows.Scan(&key, &address); err != nil {
			return nil, fmt.Errorf("scan unspent withdrawal: %w", err)
		}
		outpoint, err := chain.OutPointFromKey(key)
		if err != nil {
			return nil, err
		}
		if len(address) != len(chain.Address{}) {
			return nil, fmt.Errorf("withdrawal %s has a %d byte address", outpoint, len(address))
		}
		row := WithdrawalOutput{OutPoint: outpoint}
		copy(row.Address[:], address)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read unspent withdrawals: %w", err)
	}
	return out, nil
}

// BundlesBuiltAt lists the m6id of each bundle that spent outputs at one
// height.
func (s *Store) BundlesBuiltAt(ctx context.Context, height uint32) ([]chain.Hash, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT spent_source FROM outputs
		 WHERE spent_kind = $1 AND spent_height = $2`,
		int16(chain.SpendWithdrawal), int32(height))
	if err != nil {
		return nil, fmt.Errorf("read bundles built at height %d: %w", height, err)
	}
	defer rows.Close()

	var out []chain.Hash
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan bundle m6id: %w", err)
		}
		if len(raw) != len(chain.Hash{}) {
			return nil, fmt.Errorf("bundle m6id is %d bytes, want 32", len(raw))
		}
		var m6id chain.Hash
		copy(m6id[:], raw)
		out = append(out, m6id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read bundles built at height %d: %w", height, err)
	}
	return out, nil
}

// BundleReturned reports whether a failed or dropped bundle already created
// its outputs again.
func (s *Store) BundleReturned(ctx context.Context, m6id chain.Hash) (bool, error) {
	var returned bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM outputs WHERE kind = $1 AND source_id = $2)`,
		int16(chain.KindUnsuccessfulWithdrawal), m6id[:]).Scan(&returned)
	if err != nil {
		return false, fmt.Errorf("read returns of bundle %s: %w", chain.BitcoinHash(m6id), err)
	}
	return returned, nil
}
