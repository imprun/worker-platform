package main

import "testing"

func TestValidateProductionListenerIsOptInAndSeparate(t *testing.T) {
	for _, check := range []struct {
		name, config, token, address string
		wantError                    bool
	}{
		{name: "disabled"},
		{name: "enabled", config: "config.json", token: "token", address: "127.0.0.1:9444"},
		{name: "incomplete", config: "config.json", address: ":9444", wantError: true},
		{name: "shares job port", config: "config.json", token: "token", address: "127.0.0.1:8084", wantError: true},
		{name: "ephemeral port", config: "config.json", token: "token", address: ":0", wantError: true},
	} {
		t.Run(check.name, func(t *testing.T) {
			err := validateProductionListener(check.config, check.token, check.address, ":8084")
			if (err != nil) != check.wantError {
				t.Fatalf("validate listener: %v", err)
			}
		})
	}
}

func TestReadWorkerProductionConfigRequiresAnIsolatedNamespaceAndTLS(t *testing.T) {
	const valid = `{"scope":{"organizationId":"org","projectId":"test-project"},"target":{"namespace":"isolated-production"},"tlsCertFile":"tls.crt","tlsKeyFile":"tls.key"}`
	cfg, err := readWorkerProductionConfig([]byte(valid), "development")
	if err != nil || cfg.Scope.ProjectID != "test-project" || cfg.Target.Namespace != "isolated-production" {
		t.Fatalf("read production release config: %v", err)
	}
	if _, err := readWorkerProductionConfig([]byte(valid), "isolated-production"); err == nil {
		t.Fatal("allowed the Development namespace")
	}
	if _, err := readWorkerProductionConfig([]byte(valid+"null"), "development"); err == nil {
		t.Fatal("allowed trailing content")
	}
	const noTLS = `{"scope":{"organizationId":"org","projectId":"test-project"},"target":{"namespace":"isolated-production"}}`
	if _, err := readWorkerProductionConfig([]byte(noTLS), "development"); err == nil {
		t.Fatal("allowed an unencrypted release listener")
	}
}
