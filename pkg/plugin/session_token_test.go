// Copyright © 2023 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.
package plugin

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oracle/oci-go-sdk/v65/monitoring"
)

// writeSession writes one session (key and token) into its own directory and
// points the config file at it, the way a session refresher replaces a profile.
func writeSession(t *testing.T, dir string, version string, token string) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	versionDir := filepath.Join(dir, version)
	if err := os.MkdirAll(versionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(versionDir, "key.pem")
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(versionDir, "token")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("[DEFAULT]\nregion=us-ashburn-1\ntenancy=ocid1.tenancy.oc1..example\nfingerprint=00:00\nkey_file=%s\nsecurity_token_file=%s\n", keyFile, tokenFile)
	tmp := filepath.Join(dir, "config.tmp")
	if err := os.WriteFile(tmp, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "config")); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestSessionTokenConfigProvider_FollowsARefreshedSession(t *testing.T) {
	dir := t.TempDir()
	firstKey := writeSession(t, dir, "v1", "first-token")

	provider, err := sessionTokenConfigProvider(filepath.Join(dir, "config"), "")
	if err != nil {
		t.Fatalf("sessionTokenConfigProvider: %v", err)
	}
	if keyID, _ := provider.KeyID(); keyID != "ST$first-token" {
		t.Errorf("KeyID = %q, want the first session token", keyID)
	}
	if key, _ := provider.PrivateRSAKey(); !key.Equal(firstKey) {
		t.Error("PrivateRSAKey is not the first session key")
	}
	if region, _ := provider.Region(); region != "us-ashburn-1" {
		t.Errorf("Region = %q", region)
	}

	secondKey := writeSession(t, dir, "v2", "second-token")
	if keyID, _ := provider.KeyID(); keyID != "ST$second-token" {
		t.Errorf("KeyID after refresh = %q, want the second session token", keyID)
	}
	if key, _ := provider.PrivateRSAKey(); !key.Equal(secondKey) {
		t.Error("PrivateRSAKey after refresh is not the second session key")
	}
}

func TestSessionTokenConfigProvider_BadSettingsFail(t *testing.T) {
	dir := t.TempDir()
	writeSession(t, dir, "v1", "token")
	for name, args := range map[string][2]string{
		"no config file":      {"", ""},
		"missing config file": {filepath.Join(dir, "absent"), ""},
		"missing profile":     {filepath.Join(dir, "config"), "OTHER"},
	} {
		if _, err := sessionTokenConfigProvider(args[0], args[1]); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestSessionTokenConfigProvider_ClientSignsWithTheCurrentSession(t *testing.T) {
	dir := t.TempDir()
	writeSession(t, dir, "v1", "first-token")
	provider, err := sessionTokenConfigProvider(filepath.Join(dir, "config"), "")
	if err != nil {
		t.Fatalf("sessionTokenConfigProvider: %v", err)
	}
	client, err := monitoring.NewMonitoringClientWithConfigurationProvider(provider)
	if err != nil {
		t.Fatalf("NewMonitoringClientWithConfigurationProvider: %v", err)
	}
	if !strings.Contains(client.Host, "us-ashburn-1") {
		t.Errorf("client host = %q, want the profile's region", client.Host)
	}
	if !client.IsRefreshableAuthType() {
		t.Error("client does not retry a 401 with a fresh signature")
	}

	for _, token := range []string{"first-token", "second-token"} {
		if token == "second-token" {
			writeSession(t, dir, "v2", token)
		}
		request, _ := http.NewRequest(http.MethodGet, client.Host+"/20180401/metrics", nil)
		request.Header.Set("date", "Sat, 12 Dec 2026 00:00:00 GMT")
		if err := client.Signer.Sign(request); err != nil {
			t.Fatalf("Sign: %v", err)
		}
		if auth := request.Header.Get("Authorization"); !strings.Contains(auth, `keyId="ST$`+token+`"`) {
			t.Errorf("Authorization = %q, want keyId of %s", auth, token)
		}
	}
}
