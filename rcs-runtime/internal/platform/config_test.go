package platform

import (
	"strings"
	"testing"
)

func TestLoadConfigReportsMissingFields(t *testing.T) {
	_, err := loadConfig(func(string) string { return " " })
	if err == nil {
		t.Fatal("expected an error for missing configuration")
	}
	for _, name := range []string{"RCS_SITE_ID", "RCS_HTTP_ADDR"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("missing field %s in error %q", name, err)
		}
	}
}

func TestLoadConfigValidatesListenAddress(t *testing.T) {
	for _, address := range []string{"localhost", "localhost:http", "127.0.0.1:65536", "::1:8080"} {
		t.Run(address, func(t *testing.T) {
			values := map[string]string{"RCS_SITE_ID": "dev-site", "RCS_HTTP_ADDR": address}
			_, err := loadConfig(func(key string) string { return values[key] })
			if err == nil || !strings.Contains(err.Error(), "RCS_HTTP_ADDR") {
				t.Fatalf("want a listen address error for %q, got %v", address, err)
			}
		})
	}

	values := map[string]string{"RCS_SITE_ID": " dev-site ", "RCS_HTTP_ADDR": " [::1]:0 "}
	cfg, err := loadConfig(func(key string) string { return values[key] })
	if err != nil || cfg.siteID != "dev-site" || cfg.httpAddr != "[::1]:0" {
		t.Fatalf("unexpected configuration %+v, error %v", cfg, err)
	}
}
