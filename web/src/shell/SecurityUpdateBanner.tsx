import { useQuery } from "@tanstack/react-query";
import { api } from "../api/client";
import { InlineAlert, Txt } from "../ui";

/**
 * A red line at the top of the console for a platform administrator whose
 * installation lacks security fixes that a newer release has, until it is
 * upgraded (GET /api/me → security_update, which the gateway knows when the
 * operator set UPDATE_CHECK=true; docs/SECURITY.md). Nothing for anyone else.
 */
export function SecurityUpdateBanner() {
  const { data: me } = useQuery({ queryKey: ["me-plan"], queryFn: api.getMe, staleTime: 60_000 });
  const u = me?.security_update;
  if (!u) return null;
  return (
    <div data-testid="security-update-banner" style={{ marginBottom: 12 }}>
      <InlineAlert tone="danger">
        <strong>Security fixes are waiting.</strong>{" "}
        <Txt>{`This installation runs ${u.running}, and release ${u.fixed_in} fixes security problems in it${u.newest && u.newest !== u.fixed_in ? ` (the newest is ${u.newest})` : ""}. Upgrade now:`}</Txt>{" "}
        <code style={{ whiteSpace: "nowrap" }}>./setup.sh upgrade</code>
        <Txt>, or on Kubernetes the upgrade steps of the self-hosting guide.</Txt>{" "}
        <a href={u.url} target="_blank" rel="noreferrer"><Txt>{`What changed in ${u.fixed_in}`}</Txt></a>
      </InlineAlert>
    </div>
  );
}
