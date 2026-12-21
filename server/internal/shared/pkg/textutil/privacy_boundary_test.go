package textutil

import "testing"

func TestPrivateAddressBoundary(t *testing.T) {
	for _, s := range []string{"addr:fe80::1", "::1:", "::1", "::ffff:192.168.1.2", "addr:fd00::"} {
		if !HasPrivateHint(s) {
			t.Errorf("missed %s", s)
		}
	}
	if HasPrivateHint("addr:2001:db8::1") {
		t.Error("public example address blocked")
	}
}
