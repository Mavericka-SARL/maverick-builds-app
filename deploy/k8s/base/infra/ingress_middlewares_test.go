package infra

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Traefik serves no route whose middleware it cannot find, and names one by
// its namespace. So every middleware an Ingress names must exist under the
// namespace it is deployed to, in the staging example as well; and every
// route, the console's and the sign-in host's, sends HSTS.
func TestIngressMiddlewaresExistAndEveryRouteSendsHSTS(t *testing.T) {
	type object struct {
		Kind     string `yaml:"kind"`
		Metadata struct {
			Name        string            `yaml:"name"`
			Annotations map[string]string `yaml:"annotations"`
		} `yaml:"metadata"`
		Spec struct {
			Headers struct {
				STSSeconds int `yaml:"stsSeconds"`
			} `yaml:"headers"`
		} `yaml:"spec"`
	}
	read := func(path string) (objects []object) {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close() //nolint:errcheck
		for dec := yaml.NewDecoder(f); ; {
			var o object
			if err := dec.Decode(&o); errors.Is(err, io.EOF) {
				return objects
			} else if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			objects = append(objects, o)
		}
	}

	base := read("../ingress.yaml")
	var middlewares, ingresses []string
	for _, o := range base {
		switch o.Kind {
		case "Middleware":
			middlewares = append(middlewares, o.Metadata.Name)
			if o.Metadata.Name == "hsts" && o.Spec.Headers.STSSeconds != 31536000 {
				t.Errorf("the hsts middleware sends %d seconds, want a year", o.Spec.Headers.STSSeconds)
			}
		case "Ingress":
			ingresses = append(ingresses, o.Metadata.Name)
		}
	}
	for path, namespace := range map[string]string{
		"../ingress.yaml": "mavericks",
		"../../overlays/staging.example/staging.yaml": "mavericks-staging",
	} {
		var seen []string
		for _, o := range read(path) {
			if o.Kind != "Ingress" {
				continue
			}
			seen = append(seen, o.Metadata.Name)
			names := strings.Split(o.Metadata.Annotations["traefik.ingress.kubernetes.io/router.middlewares"], ",")
			if !slices.Contains(names, namespace+"-hsts@kubernetescrd") {
				t.Errorf("%s: %s sends no HSTS: %v", path, o.Metadata.Name, names)
			}
			for _, name := range names {
				plain := strings.TrimSuffix(strings.TrimPrefix(name, namespace+"-"), "@kubernetescrd")
				if !slices.Contains(middlewares, plain) {
					t.Errorf("%s: %s names %q, which does not exist in %s", path, o.Metadata.Name, name, namespace)
				}
			}
		}
		slices.Sort(seen)
		slices.Sort(ingresses)
		if !slices.Equal(seen, ingresses) {
			t.Errorf("%s: Ingresses %v, want %v", path, seen, ingresses)
		}
	}
}
