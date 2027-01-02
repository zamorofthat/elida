package mcpcatalog

import (
	"strings"
	"testing"
)

func TestMCPBinding(t *testing.T) {
	const previous = "ec1e27d9de301dd632a401f1ec8d2fca2bd00286642d9ec55f72223569f3c2cb"
	if SchemaDigest() != previous {
		t.Fatal("v1 session agreement changed")
	}
	r := Registration{ServerID: ServerID, Revision: 1, ProtocolVersion: ProtocolVersion, SchemaSHA256: previous, BinarySHA256: strings.Repeat("a", 64), ResourceSHA256: strings.Repeat("b", 64)}
	a, b := r.NewBinding(), r.NewBinding()
	if a == (Binding{}) || a == b || a.Generation == "" || a.Generation == b.Generation || a.RegistrationID != ServerID || a.Revision != 1 || len(a.ContractDigest) != 64 || a.ContractDigest != b.ContractDigest {
		t.Fatal("invalid process binding")
	}
	other := r
	other.BinarySHA256 = strings.Repeat("c", 64)
	if other.NewBinding().ContractDigest == a.ContractDigest {
		t.Error("binary not bound")
	}
	other = r
	other.ResourceSHA256 = strings.Repeat("c", 64)
	if other.NewBinding().ContractDigest == a.ContractDigest {
		t.Error("resource not bound")
	}
	other = r
	other.Revision = 2
	if other.NewBinding().Revision == a.Revision {
		t.Error("revision not bound")
	}
	other.ProtocolVersion = "old"
	if other.NewBinding() != (Binding{}) {
		t.Fatal("invalid registration minted binding")
	}
}
