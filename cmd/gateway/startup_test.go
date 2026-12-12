package main

import "testing"

func TestDatabaseLabelLeavesOutTheCredentials(t *testing.T) {
	for dsn, want := range map[string]string{
		"postgres://mavericks:secret@localhost:5432/mavericks?sslmode=disable": "localhost:5432/mavericks",
		"postgres://u:p@db.internal/tenant_x":                                  "db.internal/tenant_x",
		"host=localhost user=u password=p dbname=x":                            "(not a URL)",
	} {
		if got := databaseLabel(dsn); got != want {
			t.Errorf("databaseLabel(%q) = %q, want %q", dsn, got, want)
		}
	}
}

func TestDevModeGatewayListensOnLoopbackUnlessTold(t *testing.T) {
	for _, c := range []struct {
		configured string
		dev        bool
		want       string
	}{
		{"", false, ""},
		{"", true, "127.0.0.1"},
		{"0.0.0.0", true, "0.0.0.0"},
		{"10.0.0.5", false, "10.0.0.5"},
	} {
		if got := listenHost(c.configured, c.dev); got != c.want {
			t.Errorf("listenHost(%q, %v) = %q, want %q", c.configured, c.dev, got, c.want)
		}
	}
}
