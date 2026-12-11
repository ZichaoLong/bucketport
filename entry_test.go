package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestEntrySelectionAndTransferPolicy(t *testing.T) {
	isolated(t)
	empty := Config{}
	if _, err := selectedEntry(entry{}, empty, false); err == nil {
		t.Fatal("missing entry")
	}
	if got, err := selectedEntry(entry{}, empty, true); err != nil || got.Profile != "system" {
		t.Fatal(got, err)
	}

	cli := func(line string) {
		t.Helper()
		if err := run(strings.Fields(line)); err != nil {
			t.Fatal(line, err)
		}
	}
	first := configDir()
	cli("profile add same --region test --root obs://example/a/ --credential key")
	cli("config default --host same")
	cfg, err := loadConfig()
	if err != nil || cfg.Default == nil || cfg.Default.Host != "same" {
		t.Fatal(cfg, err)
	}
	got, err := selectedEntry(entry{}, cfg, true)
	if err != nil || got != (entry{Host: "same"}) {
		t.Fatal(got, err)
	}
	got, err = selectedEntry(entry{Profile: "same"}, cfg, true)
	if err != nil || got != (entry{Profile: "same"}) {
		t.Fatal(got, err)
	}
	cli("config default --profile same")
	cli("profile remove same")
	if _, err := openClient(entry{}); err == nil || !strings.Contains(err.Error(), "same") {
		t.Fatal("removed default silently redirected", err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(filepath.Dir(first), "other"))
	cfg, err = loadConfig()
	if err != nil || cfg.Default != nil {
		t.Fatal(cfg, err)
	}
	if err := json.Unmarshal([]byte(`{"default":"east"}`), &cfg); err != nil || cfg.Default.Profile != "east" {
		t.Fatal("legacy default", cfg, err)
	}

	cli("config jobs 12")
	withJobs := func(jobs string) options { return options{v: map[string]string{"jobs": jobs}} }
	for _, target := range []entry{{Profile: "same"}, {Profile: "user-service"}, {Host: "same"}} {
		c := &Client{target: target}
		offline := func() (limitStatus, bool, error) {
			t.Fatal("contacted local site scheduler", target)
			return limitStatus{}, false, nil
		}
		p, err := c.transferPolicy(options{}, offline)
		if err != nil || p.Jobs != 12 || p.Station != nil {
			t.Fatal(target, p, err)
		}
		p, err = c.transferPolicy(withJobs("7"), offline)
		if err != nil || p.Jobs != 7 {
			t.Fatal(p, err)
		}
	}
	c := &Client{target: entry{Profile: "system"}}
	station := func() (limitStatus, bool, error) { return limitStatus{Limits: defaultLimits()}, true, nil }
	p, err := c.transferPolicy(options{}, station)
	if err != nil || p.Jobs != 4 || p.Station == nil {
		t.Fatal(p, err)
	}
	if _, err := c.transferPolicy(withJobs("12"), station); err == nil || !strings.Contains(err.Error(), "12") || !strings.Contains(err.Error(), "4") {
		t.Fatal(err)
	}
	if p, err := c.transferPolicy(withJobs("2"), station); err != nil || p.Jobs != 2 {
		t.Fatal(p, err)
	}
	if _, err := c.transferPolicy(withJobs(""), station); err == nil {
		t.Fatal("empty explicit job count accepted")
	}
}
