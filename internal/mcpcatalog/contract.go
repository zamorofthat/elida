// Package mcpcatalog defines the one catalog contract shared by the proxy and
// trusted runner. Discovery can verify these terms, never add permissions.
package mcpcatalog

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"regexp"
	"strings"
)

const (
	ServerID        = "catalog-local"
	ServerVersion   = "1.0.0"
	ProtocolVersion = "2026-07-28"
	Tool            = "catalog_read"
	InputSchema     = `{"additionalProperties":false,"properties":{"id":{"enum":["dependency-01"],"type":"string"}},"required":["id"],"type":"object"}`
	OutputSchema    = `{"additionalProperties":false,"properties":{"status":{"enum":["available","unavailable"],"type":"string"}},"required":["status"],"type":"object"}`
)

// Registration holds operator pins only. The runner owns both paths.
type Registration struct {
	ServerID        string `yaml:"server_id"`
	Revision        uint64 `yaml:"revision"`
	ProtocolVersion string `yaml:"protocol_version"`
	SchemaSHA256    string `yaml:"schema_sha256"`
	BinarySHA256    string `yaml:"binary_sha256"`
	ResourceSHA256  string `yaml:"resource_sha256"`
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// SchemaDigest preserves the v1 session agreement's canonical input hash.
func SchemaDigest() string { return digest(InputSchema) }

func validPin(pin string) bool {
	if len(pin) != sha256.Size*2 || strings.ToLower(pin) != pin {
		return false
	}
	_, err := hex.DecodeString(pin)
	return err == nil
}

func (r Registration) Valid() bool {
	return r.ServerID == ServerID && r.Revision != 0 && r.ProtocolVersion == ProtocolVersion &&
		r.SchemaSHA256 == SchemaDigest() && validPin(r.BinarySHA256) && validPin(r.ResourceSHA256)
}

// Binding identifies a specific child of an immutable registration. It carries
// no authority by itself and is never reused across process restarts.
type Binding struct {
	RegistrationID string `json:"registration_id"`
	Revision       uint64 `json:"revision"`
	ContractDigest string `json:"contract_digest"`
	Generation     string `json:"generation"`
}

func (r Registration) contractDigest() string {
	contract := strings.Join([]string{"catalog.read/v1", "catalog", r.ServerID, ServerVersion, r.ProtocolVersion, Tool, r.SchemaSHA256, OutputSchema, r.BinarySHA256, r.ResourceSHA256}, "\x00")
	return digest(contract)
}

func (r Registration) NewBinding() Binding {
	if !r.Valid() {
		return Binding{}
	}
	return Binding{RegistrationID: r.ServerID, Revision: r.Revision, ContractDigest: r.contractDigest(), Generation: rand.Text()}
}

func (b Binding) IsZero() bool { return b == (Binding{}) }

var processGeneration = regexp.MustCompile(`^[A-Z2-7]{26}$`)

func (b Binding) Valid() bool {
	return b.RegistrationID == ServerID && b.Revision != 0 && validPin(b.ContractDigest) && processGeneration.MatchString(b.Generation)
}

// Only omission selects a local adapter. A present null or empty object
// must never downgrade the operation to a local read.
func (b *Binding) UnmarshalJSON(data []byte) error {
	type wire Binding
	var v wire
	if json.Unmarshal(data, &v, json.RejectUnknownMembers(true)) != nil || !Binding(v).Valid() {
		return errors.New("invalid MCP binding")
	}
	*b = Binding(v)
	return nil
}

// Accepts checks operator pins. Only the trusted runner can attest which
// process is live, so the turn separately binds its generation.
func (r Registration) Accepts(b Binding) bool {
	if r == (Registration{}) {
		return b.IsZero()
	}
	return r.Valid() && b.Valid() && b.Revision == r.Revision && b.RegistrationID == r.ServerID && b.ContractDigest == r.contractDigest()
}
