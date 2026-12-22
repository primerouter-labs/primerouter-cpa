package kiro

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// machineID mirrors kiro.rs machine_id.rs so a credential presents the same
// device fingerprint whether kiro-rs or this plugin is using it.
// When officialClient omits refreshToken, derive a stable per-account seed so
// separate local accounts do not collide on an empty token hash.
func machineID(c Credential) string {
	if id := normalizeMachineID(c.MachineID); id != "" {
		return id
	}
	if c.AuthMethod == AuthMethodAPIKey {
		return sha256Hex("KiroAPIKey/" + c.KiroAPIKey)
	}
	seed := firstNonEmpty(c.RefreshToken, c.ProfileArn, c.UserID, c.Email, c.ClientID, c.AccessToken)
	return sha256Hex("KotlinNativeAPI/" + seed)
}

func normalizeMachineID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) == 64 && isHex(id) {
		return id
	}
	if compact := strings.ReplaceAll(id, "-", ""); len(compact) == 32 && isHex(compact) {
		return compact + compact
	}
	return ""
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
