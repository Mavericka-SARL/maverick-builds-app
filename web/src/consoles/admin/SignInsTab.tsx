import { useState } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { api, type SignInPolicy, type SignInRecord } from "../../api/client";
import { Button, Card, EmptyState, ErrorState, InlineAlert, LoadingState, Select, StatusBadge, Table, Td, Th, Tr, Txt } from "../../ui";
import type { DesignTone } from "../../ui/types";

/** What each of the sign-in service's events means to an administrator. */
const EVENT: Record<string, { label: string; tone: DesignTone }> = {
  LOGIN: { label: "Signed in", tone: "success" },
  LOGIN_ERROR: { label: "Sign-in failed", tone: "danger" },
  LOGOUT: { label: "Signed out", tone: "neutral" },
  SEND_RESET_PASSWORD: { label: "Password reset sent", tone: "info" },
  RESET_PASSWORD: { label: "Password reset", tone: "info" },
  RESET_PASSWORD_ERROR: { label: "Password reset failed", tone: "warning" },
  UPDATE_PASSWORD: { label: "Password changed", tone: "info" },
  UPDATE_PASSWORD_ERROR: { label: "Password change failed", tone: "warning" },
  UPDATE_TOTP: { label: "Two-step sign-in set up", tone: "info" },
  REMOVE_TOTP: { label: "Two-step sign-in removed", tone: "warning" },
  UPDATE_CREDENTIAL: { label: "Sign-in method changed", tone: "info" },
  REMOVE_CREDENTIAL: { label: "Sign-in method removed", tone: "warning" },
};
/** Why a sign-in failed, in the sign-in service's words and ours. */
const REASON: Record<string, string> = {
  invalid_user_credentials: "wrong password or code",
  user_not_found: "no such account",
  user_disabled: "account disabled",
  user_temporarily_disabled: "made to wait after too many failures",
  expired_code: "the sign-in page was left open too long",
  invalid_code: "the sign-in link was used already",
  credential_setup_required: "two-step sign-in not set up",
};
/** The applications people sign in to, by the sign-in service's client ids. */
const CLIENT: Record<string, string> = {
  "mavericks-web": "Console",
  "account-console": "Account page",
  "security-admin-console": "Keycloak admin console",
  "admin-cli": "Keycloak admin tool",
};

const when = (iso: string) => new Date(iso).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "medium" });

/**
 * Admin › Sign-ins: who signed in, when, from where, and the failures, newest
 * first, kept 90 days. A tenant's administrators see their tenant's people's;
 * a platform administrator every account's, or a tenant's chosen above
 * (docs/SECURITY_CHECK.md).
 */
export function SignInsTab() {
  const [person, setPerson] = useState("");
  const [failed, setFailed] = useState(false);
  const q = useInfiniteQuery({
    queryKey: ["sign-ins", person, failed],
    queryFn: ({ pageParam }) => api.getSignIns({ person, failed, before: pageParam }),
    initialPageParam: "",
    getNextPageParam: (last) => last.next || undefined,
  });
  if (q.isLoading) return <LoadingState label="Reading the sign-ins…" />;
  if (q.error || !q.data) return <ErrorState title="The sign-ins could not be read" message={(q.error as Error)?.message ?? ""} onRetry={() => { void q.refetch(); }} />;

  const first = q.data.pages[0];
  const records = q.data.pages.flatMap(p => p.records);
  const installation = first.scope === "installation";
  return (
    <div className="mvx-admin-stack" data-testid="sign-ins">
      <TwoStepPolicyCard />
      <p className="mvx-admin-muted" style={{ margin: 0 }}>
        <Txt>{installation
          ? `Every account's sign-ins on this installation, including names tried that have no account. Kept ${first.kept_days} days.`
          : `The sign-ins of this tenant's people, newest first. Kept ${first.kept_days} days.`}</Txt>
      </p>
      {first.read_error && (
        <InlineAlert tone="warning">
          <Txt>{`The sign-in events are not being read: ${first.read_error}. Whoever runs this installation gives the gateway's Keycloak account the view-events right (./setup.sh keycloak).`}</Txt>
        </InlineAlert>
      )}
      <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: 12 }}>
        {!installation && (
          <label style={{ display: "inline-flex", alignItems: "center", gap: 8 }}>
            <span>Person</span>
            <Select aria-label="Whose sign-ins" value={person} onChange={(e) => setPerson(e.target.value)} style={{ minWidth: 220 }}>
              <option value="">Everyone</option>
              {(first.people ?? []).map(p => <option key={p.id} value={p.id}>{p.name || p.email}</option>)}
            </Select>
          </label>
        )}
        <label style={{ display: "inline-flex", alignItems: "center", gap: 6 }}>
          <input type="checkbox" checked={failed} onChange={(e) => setFailed(e.target.checked)} />
          <span>Failures only</span>
        </label>
        <Button style={{ marginLeft: "auto" }} size="sm" variant="secondary" leadingIcon={<RefreshCw size={13} />} loading={q.isRefetching} loadingLabel="Reading…" onClick={() => { void q.refetch(); }}>
          Refresh
        </Button>
      </div>
      {records.length === 0 ? (
        <EmptyState title={failed ? "No failed sign-ins" : "No sign-ins yet"} label={`Nothing in the last ${first.kept_days} days${person ? " for this person" : ""}.`} />
      ) : (
        <Table>
          <thead>
            <tr><Th>When</Th><Th>What</Th><Th>Who</Th><Th>From</Th><Th>To</Th></tr>
          </thead>
          <tbody>
            {records.map(r => <Row key={r.id} r={r} />)}
          </tbody>
        </Table>
      )}
      {q.hasNextPage && (
        <div>
          <Button size="sm" variant="secondary" loading={q.isFetchingNextPage} loadingLabel="Reading…" onClick={() => { void q.fetchNextPage(); }}>Show older</Button>
        </div>
      )}
    </div>
  );
}

function Row({ r }: { r: SignInRecord }) {
  const ev = EVENT[r.type] ?? { label: r.type, tone: "neutral" as DesignTone };
  const reason = r.error ? REASON[r.error] ?? r.error.replace(/_/g, " ") : "";
  return (
    <Tr>
      <Td style={{ whiteSpace: "nowrap" }}><Txt>{when(r.at)}</Txt></Td>
      <Td>
        <StatusBadge tone={ev.tone}><Txt>{ev.label}</Txt></StatusBadge>
        {reason && <span className="mvx-admin-muted" style={{ marginLeft: 6, fontSize: 12 }}><Txt>{reason}</Txt></span>}
      </Td>
      <Td style={{ overflowWrap: "anywhere" }}>
        {r.name ? <><Txt>{r.name}</Txt> <span className="mvx-admin-muted"><Txt>{r.email ?? ""}</Txt></span></> : <Txt>{r.username || "—"}</Txt>}
      </Td>
      <Td style={{ overflowWrap: "anywhere" }}><Txt>{r.ip_address || "—"}</Txt></Td>
      <Td><Txt>{r.client ? CLIENT[r.client] ?? r.client : "—"}</Txt></Td>
    </Tr>
  );
}

/**
 * Two-step sign-in required of the tenant's people, or of everyone on the
 * installation: who it would stop, and the switch. The switch is refused to
 * an administrator without two-step sign-in themselves.
 */
function TwoStepPolicyCard() {
  const qc = useQueryClient();
  const { data, error } = useQuery({ queryKey: ["sign-in-policy"], queryFn: api.getSignInPolicy });
  const save = useMutation({
    mutationFn: (on: boolean) => api.updateSignInPolicy({ require_two_step: on }),
    onSuccess: (p: SignInPolicy) => qc.setQueryData(["sign-in-policy"], p),
  });
  if (error) return <InlineAlert tone="danger"><Txt>{`Two-step sign-in: ${(error as Error).message}`}</Txt></InlineAlert>;
  if (!data) return null;
  const installation = data.scope === "installation";
  const on = data.require_two_step;
  const without = data.without_two_step;
  return (
    <Card padding={16}>
      <section aria-label="Two-step sign-in" data-testid="two-step-policy">
        <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: 8 }}>
          <StatusBadge tone={on || data.installation_requires ? "success" : "neutral"}>
            <Txt>{on || data.installation_requires ? "Required" : "Not required"}</Txt>
          </StatusBadge>
          <strong>Two-step sign-in</strong>
        </div>
        <p style={{ margin: "8px 0 0" }}>
          <Txt>{`${installation
            ? (on ? "Everyone on this installation, in every tenant, signs in" : "Require everyone on this installation, in every tenant, to sign in")
            : (on ? "This tenant's people sign in" : "Require this tenant's people to sign in")} with a code from an authenticator app as well as their password.`}</Txt>
          {" "}
          <Txt>Someone without one is asked to set it up and can use nothing else until they have. API tokens, and people who sign in through Google or single sign-on, are not affected: their provider's two-step sign-in applies.</Txt>
        </p>
        {data.installation_requires && !installation && (
          <p className="mvx-admin-muted" style={{ margin: "8px 0 0" }}><Txt>The installation requires it of everyone, whatever is chosen here.</Txt></p>
        )}
        {!installation && (
          <p style={{ margin: "8px 0 0" }}>
            <Txt>{without.length === 0
              ? "Everyone who signs in with a password has two-step sign-in."
              : `${without.length === 1 ? "1 person signs" : `${without.length} people sign`} in with a password alone${on || data.installation_requires ? " and must set it up at their next visit" : ""}: ${without.map(p => p.name || p.email).join(", ")}.`}</Txt>
            {!!data.unknown && <Txt>{` ${data.unknown} could not be checked.`}</Txt>}
          </p>
        )}
        {save.error && <div style={{ marginTop: 8 }}><InlineAlert tone="danger"><Txt>{(save.error as Error).message.replace(/^\d+: /, "")}</Txt></InlineAlert></div>}
        <div style={{ display: "flex", gap: 8, marginTop: 12 }}>
          <Button size="sm" variant={on ? "secondary" : "primary"} loading={save.isPending} loadingLabel="Saving…" onClick={() => save.mutate(!on)}>
            {on ? "Stop requiring it" : "Require two-step sign-in"}
          </Button>
        </div>
      </section>
    </Card>
  );
}
