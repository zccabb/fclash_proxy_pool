package main

import (
	"testing"
)

func TestShippedRegionRules(t *testing.T) {
	primary := listenerConfig{listen: "127.0.0.1:18080", group: "Proxy", upstream: "http://127.0.0.1:17890"}
	regions, err := readRegions("regions.json", primary, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"127.0.0.1:18082": {"美国", "US01", "US-West", "🇺🇸", "United States"},
		"127.0.0.1:18083": {"菲律宾", "菲律賓", "PH01", "🇵🇭", "Philippines"},
		"127.0.0.1:18084": {"日本", "JP01", "🇯🇵", "Japan"},
		"127.0.0.1:18085": {"英国", "法国", "德國", "UK01", "GB 2", "FR-1", "DE_01", "🇫🇷", "Germany"},
		"127.0.0.1:18086": {"香港", "HK01", "🇭🇰", "Hong Kong"},
	}
	if len(regions) != len(want) {
		t.Fatal(regions)
	}
	for _, cfg := range regions {
		if _, ok := want[cfg.listen]; !ok || !cfg.preferFirst {
			t.Fatal(cfg)
		}
		for addr, names := range want {
			for _, name := range names {
				if cfg.pattern.MatchString(name) != (cfg.listen == addr) {
					t.Fatalf("%s matched incorrectly on %s", name, cfg.listen)
				}
			}
		}
		for _, name := range []string{"AUS01", "PHOTOS", "FRESH", "NODE", "SG-01"} {
			if cfg.pattern.MatchString(name) {
				t.Fatalf("%s unexpectedly matched on %s", name, cfg.listen)
			}
		}
	}
	regions, err = readRegions("regions.json", primary, []listenerConfig{{listen: "0.0.0.0:18082", fixedNode: "Exact"}})
	if err != nil || len(regions) != 4 {
		t.Fatalf("fixed port conflict: %v %v", regions, err)
	}
	for _, cfg := range regions {
		if cfg.listen == "127.0.0.1:18082" {
			t.Fatal("fixed port reused")
		}
	}
}
