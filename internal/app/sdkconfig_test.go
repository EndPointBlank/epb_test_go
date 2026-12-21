package app

import (
	"strings"
	"testing"
	"time"

	endpointblank "github.com/EndPointBlank/end_point_blank_go"
)

func TestConfigureSDKAppliesTheConfiguration(t *testing.T) {
	resetSDK(t)
	cfg := testConfig("http://intake.example:4001")
	ttl := 30 * time.Second
	cfg.CacheTTL = &ttl

	if err := ConfigureSDK(cfg); err != nil {
		t.Fatal(err)
	}

	c := endpointblank.CurrentConfiguration()
	baseURL, err := c.BaseURL()
	if err != nil {
		t.Fatal(err)
	}
	logBaseURL, err := c.LogBaseURL()
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][2]any{
		"client id":           {c.ClientID(), testClientID},
		"base URL":            {baseURL, "http://intake.example:4001"},
		"log base URL":        {logBaseURL, "http://intake.example:4001"},
		"app name":            {c.AppName(), "epb-test-go"},
		"environment":         {c.Environment(), "test"},
		"application version": {c.ApplicationVersion(), "test-sha"},
		"cache TTL":           {c.CacheTTL(), 30 * time.Second},
		"log mode":            {c.LogMode(), endpointblank.LogDelayed},
		"trust proxy headers": {c.TrustProxyHeaders(), false},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %v, want %v", name, got[0], got[1])
		}
	}
}

// An unset EPB_CACHE_TTL leaves the SDK's own default; it must not be turned
// into an explicit zero, which would disable the cache.
func TestAnUnsetCacheTTLKeepsTheSDKDefault(t *testing.T) {
	resetSDK(t)
	cfg := testConfig("http://intake.example:4001")
	cfg.CacheTTL = nil

	if err := ConfigureSDK(cfg); err != nil {
		t.Fatal(err)
	}

	if got := endpointblank.CurrentConfiguration().CacheTTL(); got != endpointblank.DefaultCacheTTL || got == 0 {
		t.Errorf("cache TTL = %v, want the SDK default %v", got, endpointblank.DefaultCacheTTL)
	}
}

// The SDK appends /api/... itself, so a base URL that already ends there would
// send every call to /api/api/... and authorize nothing. It refuses, and the
// application must stop rather than boot against it.
func TestConfigureSDKRefusesAnIntakeURLThatEndsInAPI(t *testing.T) {
	resetSDK(t)
	cfg := testConfig("http://intake.example:4001/api")

	err := ConfigureSDK(cfg)

	if err == nil || !strings.Contains(err.Error(), "/api") {
		t.Errorf("ConfigureSDK = %v, want the SDK's refusal naming /api", err)
	}
}
