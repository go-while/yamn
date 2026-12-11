package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRemailerAddressLowerCase checks that remailer.address is used in
// lower case, the spelling of key.txt, whatever the config file says.
func TestRemailerAddressLowerCase(t *testing.T) {
	isolateConfigLookup(t)
	cfgFile := filepath.Join(t.TempDir(), "yamn.yml")
	if err := os.WriteFile(cfgFile, []byte("remailer:\n    address: Mix@Example.ORG\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := (&Flags{Config: cfgFile}).ParseConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.Remailer.Address != "mix@example.org" {
		t.Errorf("remailer.address is %q, want mix@example.org", c.Remailer.Address)
	}
}
