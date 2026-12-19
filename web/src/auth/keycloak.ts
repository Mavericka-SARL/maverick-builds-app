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
 * leads back here ("Back to …", with the name of our client in the realm). The
 * path is the route of Keycloak 26's account console.
 */
export function signInSettingsUrl(): string {
  const url = new URL(keycloak.createAccountUrl({ redirectUri: window.location.origin + "/" }));
  url.pathname = url.pathname.replace(/\/$/, "") + "/account-security/signing-in";
  return url.href;
}

export default keycloak;
