package secretbox

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	k, derived, err := Key(base64.StdEncoding.EncodeToString(make([]byte, 32)), nil)
	if err != nil || derived {
		t.Fatal(err)
	}
	v, err := Seal(k, "client-secret-value")
	if err != nil || !Sealed(v) || strings.Contains(v, "client-secret-value") {
		t.Fatalf("seal: %v %q", err, v)
	}
	if p, err := Open(k, v); err != nil || p != "client-secret-value" {
		t.Fatalf("open: %v", err)
	}
	other, _, _ := Key("", []byte("another secret"))
	if _, err := Open(other, v); err == nil {
		t.Fatal("opened with a wrong key")
	}
	if p, _ := Open(k, "legacy"); p != "legacy" {
		t.Fatal("legacy plain value")
	}
	if _, _, err := Key("short", nil); err == nil {
		t.Fatal("bad key accepted")
	}
}
