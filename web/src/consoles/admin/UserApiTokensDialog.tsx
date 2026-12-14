import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Button, Dialog, useConfirm } from "../../ui";
import { api, type AdminApiToken, type AdminUser } from "../../api/client";

function when(iso: string | null): string {
  return iso ? new Date(iso).toLocaleDateString() : "never";
}

/**
 * A person's personal API tokens, for whoever may disable their account
 * (Users › API tokens, O140): what can still reach the tenant's data on
 * their behalf, and stopping one without disabling the person. Never the
 * tokens themselves. With a database per tenant a stopped token goes on
 * working in the person's other tenants; the person still sees it in their
 * own list.
 */
export function UserApiTokensDialog({ user, at, onClose }: {
  user: AdminUser | null;
  /** Addresses a call to the person's tenant (UsersPanel's atUser). */
  at: <T>(userId: string, call: () => Promise<T>) => Promise<T>;
  onClose: () => void;
}) {
  const qc = useQueryClient();
  const { confirm, confirmElement } = useConfirm();
  const key = ["admin-user-api-tokens", user?.id];
  const list = useQuery({
    queryKey: key,
    queryFn: () => at(user!.id, () => api.listAdminUserApiTokens(user!.id)),
    enabled: !!user,
  });
  const revoke = useMutation({
    mutationFn: (tokenId: string) => at(user!.id, () => api.revokeAdminUserApiToken(user!.id, tokenId)),
    onSuccess: () => void qc.invalidateQueries({ queryKey: key }),
  });
  const title = user ? `API tokens of ${user.display_name}` : "API tokens";
  const empty = user ? `${user.display_name} has no API tokens.` : "";
  return (
    <Dialog open={!!user} onClose={onClose} title={title} width={640}>
      <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
        <p className="mvx-admin-muted" style={{ margin: 0 }}>
          Scripts use these tokens to reach your tenant's data as this person. Revoke one and it stops working here at once;
          the person keeps their account.
        </p>
        {list.isLoading && <p style={{ fontSize: 12, margin: 0 }}>Loading…</p>}
        {list.error && <p className="mvx-admin-error">{(list.error as Error).message}</p>}
        {list.data && list.data.length === 0 && <p className="mvx-admin-muted" style={{ margin: 0 }}>{empty}</p>}
        {list.data && list.data.length > 0 && (
          <table className="mvx-table mvx-table--compact" aria-label={title}>
            <thead>
              <tr><th>Name</th><th>Access</th><th>Created</th><th>Expires</th><th>Last used</th><th /></tr>
            </thead>
            <tbody>
              {list.data.map((t: AdminApiToken) => (
                <tr key={t.id}>
                  <td>
                    <div>{t.name}</div>
                    <div className="mvx-admin-muted" style={{ fontSize: 11, fontFamily: "var(--font-mono, monospace)" }}>{`${t.hint}…`}</div>
                  </td>
                  <td>{t.access === "write" ? "Read and write" : "Read only"}</td>
                  <td>{when(t.created_at)}</td>
                  <td>{t.expired ? "Expired" : when(t.expires_at)}</td>
                  <td>{when(t.last_used_at)}</td>
                  <td style={{ textAlign: "right" }}>
                    {t.blocked_here ? (
                      <span className="mvx-admin-muted" title="It works in the person's other tenants">Revoked here</span>
                    ) : (
                      <Button
                        size="sm"
                        variant="ghost"
                        aria-label={`Revoke ${t.name}`}
                        disabled={revoke.isPending}
                        onClick={() => confirm({
                          title: "Revoke this token?",
                          body: `Scripts using “${t.name}” stop reaching your tenant's data at once. This cannot be undone; the person can make a new token.`,
                          confirmLabel: "Revoke",
                          onConfirm: () => revoke.mutate(t.id),
                        })}
                      >
                        Revoke
                      </Button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        {revoke.isError && <p className="mvx-admin-error" role="alert">{`Not revoked: ${(revoke.error as Error).message}`}</p>}
      </div>
      {confirmElement}
    </Dialog>
  );
}
