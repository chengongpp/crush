package bot

import (
	"bytes"
	"context"
	"crypto"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	openpgperrors "github.com/ProtonMail/go-crypto/openpgp/errors"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/google/uuid"
)

// OwnPGPInfo is the public-only view of this Bot's own OpenPGP identity.
// The private key is stored strictly on disk (0600) and never serialized over API
// or exposed to the LLM agent context.
type OwnPGPInfo struct {
	HasKey           bool   `json:"has_key"`
	Fingerprint      string `json:"fingerprint,omitempty"`
	KeyID            string `json:"key_id,omitempty"`
	UserID           string `json:"user_id,omitempty"`
	PublicKeyArmored string `json:"public_key_armored,omitempty"`
	CreatedAtMs      int64  `json:"created_at_ms,omitempty"`
}

// PGPSettingsSnapshot returns the Bot's public PGP identity and trusted keyring for humans.
type PGPSettingsSnapshot struct {
	OwnKey      OwnPGPInfo            `json:"own_key"`
	TrustedKeys []store.PGPTrustedKey `json:"trusted_keys"`
}

// GeneratePGPInput configures generation of this Bot's OpenPGP keypair.
type GeneratePGPInput struct {
	Name    string `json:"name,omitempty"`
	Email   string `json:"email,omitempty"`
	Comment string `json:"comment,omitempty"`
	Force   bool   `json:"force,omitempty"` // allow replacing an existing keypair
}

// AddTrustedPGPInput imports a trusted sender's ASCII-armored OpenPGP public key.
type AddTrustedPGPInput struct {
	Label     string `json:"label,omitempty"`
	PublicKey string `json:"public_key"`
	Enabled   *bool  `json:"enabled,omitempty"`
}

// UpdateTrustedPGPInput edits a trusted key's label or enabled state.
type UpdateTrustedPGPInput struct {
	Label   *string `json:"label,omitempty"`
	Enabled *bool   `json:"enabled,omitempty"`
}

type ownPGPMeta struct {
	Fingerprint string `json:"fingerprint"`
	KeyID       string `json:"key_id"`
	UserID      string `json:"user_id"`
	CreatedAtMs int64  `json:"created_at_ms"`
}

func (s *Service) pgpDir() string {
	return filepath.Join(s.opts.HomeDir, "pgp")
}

func (s *Service) pgpPrivatePath() string {
	return filepath.Join(s.pgpDir(), "private.asc")
}

func (s *Service) pgpPublicPath() string {
	return filepath.Join(s.pgpDir(), "public.asc")
}

func (s *Service) pgpMetaPath() string {
	return filepath.Join(s.pgpDir(), "meta.json")
}

// GetPGPSettings returns this Bot's public PGP key info (never private key) and trusted keys.
func (s *Service) GetPGPSettings(ctx context.Context) (PGPSettingsSnapshot, error) {
	own := s.loadOwnPGPInfo()
	trusted, err := s.store.ListTrustedPGPKeys(ctx)
	if err != nil {
		return PGPSettingsSnapshot{}, err
	}
	if trusted == nil {
		trusted = []store.PGPTrustedKey{}
	}
	return PGPSettingsSnapshot{
		OwnKey:      own,
		TrustedKeys: trusted,
	}, nil
}

// GenerateOwnPGPKey creates an Ed25519/Curve25519 OpenPGP keypair for this Bot
// and stores the armored private key with 0600 permissions under <bot_dir>/pgp/.
func (s *Service) GenerateOwnPGPKey(ctx context.Context, in GeneratePGPInput) (OwnPGPInfo, error) {
	s.pgpMu.Lock()
	defer s.pgpMu.Unlock()

	if !in.Force {
		if _, err := os.Stat(s.pgpPrivatePath()); err == nil {
			return OwnPGPInfo{}, errors.New("PGP keypair already exists (pass force=true to rotate)")
		}
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = s.BotIdentity()
	}
	email := strings.TrimSpace(in.Email)
	if email == "" {
		sanitized := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				return r
			}
			return '-'
		}, strings.ToLower(name))
		sanitized = strings.Trim(sanitized, "-")
		if sanitized == "" {
			sanitized = "crush-bot"
		}
		email = sanitized + "@crush.local"
	}
	comment := strings.TrimSpace(in.Comment)

	cfg := &packet.Config{
		Algorithm:   packet.PubKeyAlgoEdDSA,
		DefaultHash: crypto.SHA256,
		Time:        time.Now,
	}
	entity, err := openpgp.NewEntity(name, comment, email, cfg)
	if err != nil {
		return OwnPGPInfo{}, fmt.Errorf("failed to generate OpenPGP keypair: %w", err)
	}

	pubArmor, err := armorPublicKey(entity)
	if err != nil {
		return OwnPGPInfo{}, err
	}
	privArmor, err := armorPrivateKey(entity)
	if err != nil {
		return OwnPGPInfo{}, err
	}

	if err := os.MkdirAll(s.pgpDir(), 0o700); err != nil {
		return OwnPGPInfo{}, err
	}

	fp := strings.ToUpper(hex.EncodeToString(entity.PrimaryKey.Fingerprint))
	keyID := entity.PrimaryKey.KeyIdString()
	uid := primaryUserID(entity)
	now := time.Now().UnixMilli()

	if err := os.WriteFile(s.pgpPrivatePath(), []byte(privArmor), 0o600); err != nil {
		return OwnPGPInfo{}, err
	}
	if err := os.WriteFile(s.pgpPublicPath(), []byte(pubArmor), 0o644); err != nil {
		return OwnPGPInfo{}, err
	}
	metaBytes, _ := json.MarshalIndent(ownPGPMeta{
		Fingerprint: fp,
		KeyID:       keyID,
		UserID:      uid,
		CreatedAtMs: now,
	}, "", "  ")
	if err := os.WriteFile(s.pgpMetaPath(), metaBytes, 0o644); err != nil {
		return OwnPGPInfo{}, err
	}

	return OwnPGPInfo{
		HasKey:           true,
		Fingerprint:      fp,
		KeyID:            keyID,
		UserID:           uid,
		PublicKeyArmored: pubArmor,
		CreatedAtMs:      now,
	}, nil
}

// DeleteOwnPGPKey deletes this Bot's generated OpenPGP keypair from disk.
func (s *Service) DeleteOwnPGPKey(_ context.Context) error {
	s.pgpMu.Lock()
	defer s.pgpMu.Unlock()
	for _, p := range []string{s.pgpPrivatePath(), s.pgpPublicPath(), s.pgpMetaPath()} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// AddTrustedPGPKey parses, validates, and stores an ASCII-armored OpenPGP public key.
// Private keys are explicitly rejected to prevent accidental secret paste.
func (s *Service) AddTrustedPGPKey(ctx context.Context, in AddTrustedPGPInput) (store.PGPTrustedKey, error) {
	armored := strings.TrimSpace(in.PublicKey)
	if armored == "" {
		return store.PGPTrustedKey{}, errors.New("public_key is required")
	}
	if strings.Contains(armored, "BEGIN PGP PRIVATE KEY BLOCK") {
		return store.PGPTrustedKey{}, errors.New("private keys cannot be added to trusted keys; paste the PGP PUBLIC KEY BLOCK instead")
	}

	el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(armored))
	if err != nil || len(el) == 0 {
		return store.PGPTrustedKey{}, fmt.Errorf("invalid ASCII-armored OpenPGP public key: %w", err)
	}
	entity := el[0]
	if entity.PrivateKey != nil {
		return store.PGPTrustedKey{}, errors.New("private keys cannot be added to trusted keys")
	}

	// Re-armor strictly the public key packets so stored armor is canonical and clean.
	cleanArmor, err := armorPublicKey(entity)
	if err != nil {
		return store.PGPTrustedKey{}, err
	}
	uids := collectUserIDs(entity)
	label := strings.TrimSpace(in.Label)
	if label == "" {
		if len(uids) > 0 {
			label = uids[0]
		} else {
			label = entity.PrimaryKey.KeyIdString()
		}
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	key := store.PGPTrustedKey{
		ID:               "pgp_" + uuid.NewString()[:8],
		Label:            label,
		Fingerprint:      strings.ToUpper(hex.EncodeToString(entity.PrimaryKey.Fingerprint)),
		KeyID:            entity.PrimaryKey.KeyIdString(),
		UserIDs:          uids,
		ArmoredPublicKey: cleanArmor,
		Enabled:          enabled,
	}
	return s.store.UpsertTrustedPGPKey(ctx, key)
}

// UpdateTrustedPGPKey updates a trusted key's label or enabled status.
func (s *Service) UpdateTrustedPGPKey(ctx context.Context, id string, in UpdateTrustedPGPInput) (store.PGPTrustedKey, error) {
	return s.store.UpdateTrustedPGPKey(ctx, id, in.Label, in.Enabled)
}

// DeleteTrustedPGPKey removes a trusted key by ID.
func (s *Service) DeleteTrustedPGPKey(ctx context.Context, id string) error {
	return s.store.DeleteTrustedPGPKey(ctx, id)
}

func (s *Service) loadOwnPGPInfo() OwnPGPInfo {
	s.pgpMu.RLock()
	defer s.pgpMu.RUnlock()

	pubBytes, err := os.ReadFile(s.pgpPublicPath())
	if err != nil {
		return OwnPGPInfo{HasKey: false}
	}
	if _, err := os.Stat(s.pgpPrivatePath()); err != nil {
		return OwnPGPInfo{HasKey: false}
	}
	var meta ownPGPMeta
	if raw, err := os.ReadFile(s.pgpMetaPath()); err == nil {
		_ = json.Unmarshal(raw, &meta)
	}
	if meta.Fingerprint == "" {
		if el, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(pubBytes)); err == nil && len(el) > 0 {
			meta.Fingerprint = strings.ToUpper(hex.EncodeToString(el[0].PrimaryKey.Fingerprint))
			meta.KeyID = el[0].PrimaryKey.KeyIdString()
			meta.UserID = primaryUserID(el[0])
		}
	}
	return OwnPGPInfo{
		HasKey:           true,
		Fingerprint:      meta.Fingerprint,
		KeyID:            meta.KeyID,
		UserID:           meta.UserID,
		PublicKeyArmored: string(pubBytes),
		CreatedAtMs:      meta.CreatedAtMs,
	}
}

func (s *Service) loadOwnSigningEntity() (*openpgp.Entity, OwnPGPInfo, error) {
	s.pgpMu.RLock()
	defer s.pgpMu.RUnlock()

	privBytes, err := os.ReadFile(s.pgpPrivatePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, OwnPGPInfo{HasKey: false}, nil
		}
		return nil, OwnPGPInfo{}, err
	}
	el, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(privBytes))
	if err != nil || len(el) == 0 {
		return nil, OwnPGPInfo{}, fmt.Errorf("failed to load bot PGP private key: %w", err)
	}
	entity := el[0]
	info := OwnPGPInfo{
		HasKey:      true,
		Fingerprint: strings.ToUpper(hex.EncodeToString(entity.PrimaryKey.Fingerprint)),
		KeyID:       entity.PrimaryKey.KeyIdString(),
		UserID:      primaryUserID(entity),
	}
	return entity, info, nil
}

// canonicalInboxPayload builds the deterministic payload signed for outbound/inbound
// Crush Bot inbox messages so tampering with sender, source, subject, reply_to_url,
// thread_id, priority, or body invalidates the PGP signature.
func canonicalInboxPayload(source, sender, senderKind, replyToURL, threadID, priority, subject, body string) string {
	var sb strings.Builder
	sb.WriteString("crush-inbox-v1\n")
	sb.WriteString("source:" + strings.TrimSpace(source) + "\n")
	sb.WriteString("sender:" + strings.TrimSpace(sender) + "\n")
	sb.WriteString("sender_kind:" + strings.TrimSpace(senderKind) + "\n")
	sb.WriteString("reply_to_url:" + strings.TrimRight(strings.TrimSpace(replyToURL), "/") + "\n")
	sb.WriteString("thread_id:" + strings.TrimSpace(threadID) + "\n")
	sb.WriteString("priority:" + strings.TrimSpace(priority) + "\n")
	sb.WriteString("subject:" + strings.TrimSpace(subject) + "\n\n")
	sb.WriteString(strings.TrimSpace(body))
	return sb.String()
}

// signCanonicalInboxPayload signs canonical inbox text with this Bot's own PGP key,
// returning ("", OwnPGPInfo{HasKey:false}, nil) if this Bot has no PGP keypair yet.
func (s *Service) signCanonicalInboxPayload(payload string) (string, OwnPGPInfo, error) {
	entity, info, err := s.loadOwnSigningEntity()
	if err != nil || entity == nil {
		return "", info, err
	}
	var sigBuf bytes.Buffer
	cfg := &packet.Config{DefaultHash: crypto.SHA256}
	if err := openpgp.ArmoredDetachSign(&sigBuf, entity, strings.NewReader(payload), cfg); err != nil {
		return "", info, fmt.Errorf("failed to PGP-sign outbound inbox message: %w", err)
	}
	return sigBuf.String(), info, nil
}

type inboundPGPVerdict struct {
	CleanBody           string
	Suspicious          bool
	TrustStatus         store.InboxTrustStatus
	VerifiedKeyLabel    string
	VerifiedFingerprint string
}

// verifyInboundPGP automatically verifies an inbound inbox message against this Bot's
// enabled trusted PGP public keys.
//
// Rules:
//   - Valid signature matching an enabled trusted PGP key -> Suspicious=false, TrustStatus="trusted"
//   - No signature -> Suspicious=true, TrustStatus="unsigned"
//   - Signature by an unknown/disabled key -> Suspicious=true, TrustStatus="untrusted"
//   - Invalid/tampered signature -> Suspicious=true, TrustStatus="invalid"
//   - Clearsigned bodies (`-----BEGIN PGP SIGNED MESSAGE-----`) have their PGP armor
//     stripped so ZERO PGP headers/signatures ever leak into the stored body or agent context.
func (s *Service) verifyInboundPGP(
	ctx context.Context,
	source, sender, senderKind, replyToURL, threadID, priority, subject, rawBody, detachedSig string,
) inboundPGPVerdict {
	cleanBody := strings.TrimSpace(rawBody)
	sig := strings.TrimSpace(detachedSig)

	// Check for inline clearsigned PGP body (e.g. `gpg --clearsign`).
	var clearsignedBlock *clearsign.Block
	if strings.Contains(cleanBody, "-----BEGIN PGP SIGNED MESSAGE-----") {
		if blk, _ := clearsign.Decode([]byte(cleanBody)); blk != nil {
			clearsignedBlock = blk
			cleanBody = strings.TrimSpace(string(blk.Plaintext))
		}
	}

	// No signature present at all -> mark suspicious (unsigned).
	if sig == "" && clearsignedBlock == nil {
		return inboundPGPVerdict{
			CleanBody:   cleanBody,
			Suspicious:  true,
			TrustStatus: store.InboxTrustUnsigned,
		}
	}

	trustedList, err := s.store.ListTrustedPGPKeys(ctx)
	if err != nil {
		return inboundPGPVerdict{
			CleanBody:   cleanBody,
			Suspicious:  true,
			TrustStatus: store.InboxTrustInvalid,
		}
	}

	var keyring openpgp.EntityList
	byFingerprint := make(map[string]store.PGPTrustedKey)
	for _, tk := range trustedList {
		if !tk.Enabled || strings.TrimSpace(tk.ArmoredPublicKey) == "" {
			continue
		}
		el, err := openpgp.ReadArmoredKeyRing(strings.NewReader(tk.ArmoredPublicKey))
		if err != nil {
			continue
		}
		for _, ent := range el {
			keyring = append(keyring, ent)
			fp := strings.ToUpper(hex.EncodeToString(ent.PrimaryKey.Fingerprint))
			byFingerprint[fp] = tk
		}
	}

	if len(keyring) == 0 {
		// Signature provided, but no enabled trusted PGP keys are configured.
		return inboundPGPVerdict{
			CleanBody:   cleanBody,
			Suspicious:  true,
			TrustStatus: store.InboxTrustUntrusted,
		}
	}

	var signer *openpgp.Entity
	var verifyErr error

	if sig != "" {
		// 1) Try canonical Crush inbox envelope (used by Bot-to-Bot and structured integrations).
		canonical := canonicalInboxPayload(source, sender, senderKind, replyToURL, threadID, priority, subject, cleanBody)
		signer, verifyErr = openpgp.CheckArmoredDetachedSignature(keyring, strings.NewReader(canonical), strings.NewReader(sig), nil)
		// 2) Fallback: allow standard external `gpg --detach-sign --armor` over raw body directly.
		if verifyErr != nil && cleanBody != "" {
			if s2, e2 := openpgp.CheckArmoredDetachedSignature(keyring, strings.NewReader(cleanBody), strings.NewReader(sig), nil); e2 == nil {
				signer, verifyErr = s2, nil
			}
		}
	} else if clearsignedBlock != nil && clearsignedBlock.ArmoredSignature != nil {
		signer, verifyErr = openpgp.CheckDetachedSignature(keyring, bytes.NewReader(clearsignedBlock.Bytes), clearsignedBlock.ArmoredSignature.Body, nil)
	}

	if verifyErr == nil && signer != nil {
		fp := strings.ToUpper(hex.EncodeToString(signer.PrimaryKey.Fingerprint))
		label := primaryUserID(signer)
		if tk, ok := byFingerprint[fp]; ok && tk.Label != "" {
			label = tk.Label
		}
		return inboundPGPVerdict{
			CleanBody:           cleanBody,
			Suspicious:          false,
			TrustStatus:         store.InboxTrustTrusted,
			VerifiedKeyLabel:    label,
			VerifiedFingerprint: fp,
		}
	}

	if errors.Is(verifyErr, openpgperrors.ErrUnknownIssuer) {
		return inboundPGPVerdict{
			CleanBody:   cleanBody,
			Suspicious:  true,
			TrustStatus: store.InboxTrustUntrusted,
		}
	}
	return inboundPGPVerdict{
		CleanBody:   cleanBody,
		Suspicious:  true,
		TrustStatus: store.InboxTrustInvalid,
	}
}

// seedConfiguredTrustedKeys imports any static trusted PGP public keys declared
// in `crush.json` (`bot.pgp_trusted_keys`) on startup.
func (s *Service) seedConfiguredTrustedKeys(ctx context.Context) {
	if len(s.opts.TrustedPGPKeys) == 0 {
		return
	}
	for label, pub := range s.opts.TrustedPGPKeys {
		if strings.TrimSpace(pub) == "" {
			continue
		}
		_, _ = s.AddTrustedPGPKey(ctx, AddTrustedPGPInput{
			Label:     label,
			PublicKey: pub,
		})
	}
}

func armorPublicKey(entity *openpgp.Entity) (string, error) {
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		return "", err
	}
	if err := entity.Serialize(w); err != nil {
		_ = w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func armorPrivateKey(entity *openpgp.Entity) (string, error) {
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PrivateKeyType, nil)
	if err != nil {
		return "", err
	}
	if err := entity.SerializePrivateWithoutSigning(w, nil); err != nil {
		_ = w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func collectUserIDs(entity *openpgp.Entity) []string {
	var out []string
	for name := range entity.Identities {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func primaryUserID(entity *openpgp.Entity) string {
	uids := collectUserIDs(entity)
	if len(uids) == 0 {
		return entity.PrimaryKey.KeyIdString()
	}
	return uids[0]
}
