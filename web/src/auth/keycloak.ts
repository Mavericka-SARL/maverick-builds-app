import Keycloak from "keycloak-js";
import { config } from "../config";

const keycloak = new Keycloak({
  url: config.keycloakUrl,
  realm: config.keycloakRealm,
  clientId: config.keycloakClientId,
});

/**
 * The page of the sign-in service where a person changes their own password
 * and sets up or removes two-step sign-in. It shows what is set already and
 * leads back here, under the name given ("Back to …"). The part after # is the
 * route of Keycloak 24's account console; a later one that does not know it
 * opens its first page.
 */
export function signInSettingsUrl(name: string): string {
  const url = new URL(keycloak.createAccountUrl({ redirectUri: window.location.origin + "/" }));
  url.searchParams.set("referrer", name);
  url.hash = "/account-security/signing-in";
  return url.href;
}

export default keycloak;
