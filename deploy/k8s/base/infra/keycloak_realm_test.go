package infra

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// realms reads the cluster's copy of the realm and the Compose stack's.
func realms(t *testing.T) (cluster, compose map[string]any) {
	t.Helper()
	var cm struct {
		Metadata struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
		Data map[string]string `yaml:"data"`
	}
	f, err := os.Open("keycloak.yaml")
	if err != nil {
		t.Fatalf("open manifest: %v", err)
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	for {
		if err := dec.Decode(&cm); err != nil {
			t.Fatalf("keycloak-realm ConfigMap not found in keycloak.yaml: %v", err)
		}
		if cm.Metadata.Name == "keycloak-realm" {
			break
		}
	}
	if err := json.Unmarshal([]byte(cm.Data["realm.json"]), &cluster); err != nil {
		t.Fatalf("realm.json in the ConfigMap is not JSON: %v", err)
	}

	raw, err := os.ReadFile("../../../compose/keycloak/mavericks-realm.json")
	if err != nil {
		t.Fatalf("read the Compose realm: %v", err)
	}
	if err := json.Unmarshal(raw, &compose); err != nil {
		t.Fatalf("the Compose realm is not JSON: %v", err)
	}
	return cluster, compose
}

// The realm the platform needs exists twice, like the login theme: inlined in
// the keycloak-realm ConfigMap here for the cluster, and as a file the Compose
// stack mounts (deploy/compose/keycloak/mavericks-realm.json). Both take the
// console's host name from the CONSOLE_HOST placeholder, so nothing in either
// is specific to one deployment and they can be required to be identical: a
// role, a client or a brute-force setting added to one and not the other
// would give the two install paths different sign-in behaviour.
func TestKeycloakRealmMatchesTheComposeRealm(t *testing.T) {
	cluster, compose := realms(t)
	if !reflect.DeepEqual(cluster, compose) {
		a, _ := json.MarshalIndent(cluster, "", "  ")
		b, _ := json.MarshalIndent(compose, "", "  ")
		t.Errorf("the realms have drifted — make them identical.\nkeycloak.yaml:\n%s\n\ndeploy/compose/keycloak/mavericks-realm.json:\n%s", a, b)
	}
}

// What a new install starts with: a password policy, OTP people may set up,
// and sign-in and administrator events kept for a while.
func TestKeycloakRealmSignInDefaults(t *testing.T) {
	cluster, compose := realms(t)
	for name, realm := range map[string]map[string]any{"keycloak.yaml": cluster, "the Compose realm": compose} {
		for key, want := range map[string]any{
			"passwordPolicy":            "length(12) and notUsername and notEmail and passwordHistory(3)",
			"otpPolicyType":             "totp",
			"otpPolicyAlgorithm":        "HmacSHA1", // what authenticator apps support
			"otpPolicyDigits":           6.0,
			"otpPolicyPeriod":           30.0,
			"eventsEnabled":             true,
			"adminEventsEnabled":        true,
			"adminEventsDetailsEnabled": false, // the details can hold secrets
		} {
			if got := realm[key]; got != want {
				t.Errorf("%s: %s = %v, want %v", name, key, got, want)
			}
		}
		if days, _ := realm["eventsExpiration"].(float64); days <= 0 {
			t.Errorf("%s: sign-in events never expire", name)
		}
		attributes, _ := realm["attributes"].(map[string]any)
		if attributes["adminEventsExpiration"] == nil {
			t.Errorf("%s: administrator events never expire", name)
		}
		types, _ := realm["enabledEventTypes"].([]any)
		for _, want := range []string{"LOGIN", "LOGIN_ERROR", "LOGOUT", "RESET_PASSWORD", "UPDATE_PASSWORD", "UPDATE_TOTP", "REMOVE_TOTP", "UPDATE_CREDENTIAL", "REMOVE_CREDENTIAL"} {
			if !slices.Contains(types, any(want)) {
				t.Errorf("%s: %s is not recorded", name, want)
			}
		}
		// Keycloak registers its own required actions, CONFIGURE_TOTP among
		// them, only when the file lists none. A list here would replace them
		// all, and invitations need UPDATE_PASSWORD.
		if _, listed := realm["requiredActions"]; listed {
			t.Errorf("%s: requiredActions replaces Keycloak's own list", name)
		}
	}
}
