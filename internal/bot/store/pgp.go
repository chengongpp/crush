package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// UpsertTrustedPGPKey inserts a new trusted PGP public key or updates an existing
// entry with the same fingerprint.
func (s *Store) UpsertTrustedPGPKey(ctx context.Context, key PGPTrustedKey) (PGPTrustedKey, error) {
	now := time.Now().UnixMilli()
	if key.CreatedAtMs == 0 {
		key.CreatedAtMs = now
	}
	key.UpdatedAtMs = now

	uidsJSON := "[]"
	if len(key.UserIDs) > 0 {
		if b, err := json.Marshal(key.UserIDs); err == nil {
			uidsJSON = string(b)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Preserve existing ID & created_at if same fingerprint already exists.
	var existingID string
	var existingCreated int64
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, created_at_ms FROM bot_pgp_trusted_keys WHERE fingerprint = ?`,
		key.Fingerprint,
	).Scan(&existingID, &existingCreated)
	if err == nil && existingID != "" {
		key.ID = existingID
		key.CreatedAtMs = existingCreated
	}

	_, err = s.db.ExecContext(ctx, `
INSERT INTO bot_pgp_trusted_keys (
	id, label, fingerprint, key_id, user_ids_json, armored_public_key, enabled, created_at_ms, updated_at_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(fingerprint) DO UPDATE SET
	label = excluded.label,
	key_id = excluded.key_id,
	user_ids_json = excluded.user_ids_json,
	armored_public_key = excluded.armored_public_key,
	enabled = excluded.enabled,
	updated_at_ms = excluded.updated_at_ms`,
		key.ID, key.Label, key.Fingerprint, key.KeyID, uidsJSON,
		key.ArmoredPublicKey, boolToInt(key.Enabled), key.CreatedAtMs, key.UpdatedAtMs,
	)
	if err != nil {
		return PGPTrustedKey{}, err
	}
	return key, nil
}

// ListTrustedPGPKeys returns all configured trusted PGP public keys ordered newest first.
func (s *Store) ListTrustedPGPKeys(ctx context.Context) ([]PGPTrustedKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
SELECT id, label, fingerprint, key_id, user_ids_json, armored_public_key, enabled, created_at_ms, updated_at_ms
FROM bot_pgp_trusted_keys
ORDER BY created_at_ms DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PGPTrustedKey
	for rows.Next() {
		k, err := scanTrustedPGPKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// GetTrustedPGPKey fetches one trusted PGP key by ID, or (nil, nil) if not found.
func (s *Store) GetTrustedPGPKey(ctx context.Context, id string) (*PGPTrustedKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, `
SELECT id, label, fingerprint, key_id, user_ids_json, armored_public_key, enabled, created_at_ms, updated_at_ms
FROM bot_pgp_trusted_keys
WHERE id = ?`, id)
	k, err := scanTrustedPGPKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// UpdateTrustedPGPKey updates label and/or enabled flag for an existing trusted PGP key.
func (s *Store) UpdateTrustedPGPKey(ctx context.Context, id string, label *string, enabled *bool) (PGPTrustedKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, `
SELECT id, label, fingerprint, key_id, user_ids_json, armored_public_key, enabled, created_at_ms, updated_at_ms
FROM bot_pgp_trusted_keys
WHERE id = ?`, id)
	k, err := scanTrustedPGPKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return PGPTrustedKey{}, sql.ErrNoRows
	}
	if err != nil {
		return PGPTrustedKey{}, err
	}
	if label != nil {
		k.Label = strings.TrimSpace(*label)
	}
	if enabled != nil {
		k.Enabled = *enabled
	}
	k.UpdatedAtMs = time.Now().UnixMilli()
	_, err = s.db.ExecContext(ctx, `
UPDATE bot_pgp_trusted_keys
SET label = ?, enabled = ?, updated_at_ms = ?
WHERE id = ?`, k.Label, boolToInt(k.Enabled), k.UpdatedAtMs, k.ID)
	if err != nil {
		return PGPTrustedKey{}, err
	}
	return k, nil
}

// DeleteTrustedPGPKey removes a trusted PGP key by ID.
func (s *Store) DeleteTrustedPGPKey(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM bot_pgp_trusted_keys WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func scanTrustedPGPKey(row rowScanner) (PGPTrustedKey, error) {
	var k PGPTrustedKey
	var uidsJSON string
	var enabledInt int
	err := row.Scan(
		&k.ID, &k.Label, &k.Fingerprint, &k.KeyID, &uidsJSON,
		&k.ArmoredPublicKey, &enabledInt, &k.CreatedAtMs, &k.UpdatedAtMs,
	)
	if err != nil {
		return PGPTrustedKey{}, err
	}
	k.Enabled = enabledInt != 0
	if uidsJSON != "" && uidsJSON != "[]" {
		_ = json.Unmarshal([]byte(uidsJSON), &k.UserIDs)
	}
	return k, nil
}
