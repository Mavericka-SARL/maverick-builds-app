package buildinfo

import (
	"os"
	"regexp"
	"strconv"
	"testing"
)

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"2026.12.24", "2026.12.24", 0},
		{"2026.12.24", "2026.12.24.1", -1},
		{"2026.12.24.2", "2026.12.24.10", -1},
		{"2026.12.25", "2026.12.24.9", 1},
		{"2027.01.02", "2026.12.31", 1},
	} {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestCanonical(t *testing.T) {
	for in, want := range map[string]string{"2026.12.24": "2026.12.24", "2026.12.24.1": "2026.12.24.1", "2026.12.24.007": "2026.12.24.7", "v2026.12.24": "", "2026.12.24<x>": ""} {
		if got, ok := Canonical(in); got != want || ok != (want != "") {
			t.Errorf("Canonical(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
}

func TestDescribe(t *testing.T) {
	for v, want := range map[string]string{
		"2026.12.24": "2026.12.24",
		"dev":        "a build without a release name",
		"main-81a17708c0ffee0123456789abcdef0123456789": "main at commit 81a17708c0ff",
		"something": "something",
	} {
		if got := Describe(v); got != want {
			t.Errorf("Describe(%q) = %q, want %q", v, got, want)
		}
		if IsRelease(v) != (v == "2026.12.24") {
			t.Errorf("IsRelease(%q) = %v", v, IsRelease(v))
		}
	}
}

// The database image a release ships is the PostgreSQL it is tested with.
func TestTestedPostgresIsTheImages(t *testing.T) {
	b, err := os.ReadFile("../../deploy/docker/postgres-walg/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^FROM postgres:([0-9]+)`).FindAllSubmatch(b, -1)
	if len(m) == 0 {
		t.Fatal("deploy/docker/postgres-walg/Dockerfile has no FROM postgres:<major>")
	}
	for _, x := range m {
		if n, _ := strconv.Atoi(string(x[1])); n != TestedPostgresMajor {
			t.Errorf("the database image is PostgreSQL %d, TestedPostgresMajor is %d: change one to the other", n, TestedPostgresMajor)
		}
	}
}
