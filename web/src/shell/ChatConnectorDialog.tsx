import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Check } from "lucide-react";
import { Button, Dialog, Field, InlineAlert, TextInput, useConfirm } from "../ui";
import { api } from "../api/client";
import { useConnectorInfo } from "./connectorInfo";

/**
 * How to use your models in ChatGPT and Claude: the chat connector's URL
 * and each host's client ID and secret (GET /api/connector),
 * opened from the account menu so every person finds it, whatever their role.
 * The client ID and secret are the host's, shared by everyone on the
 * deployment; each person still signs in with their own account, and reads
 * and changes only grid data their own access allows.
 */
export function CopyField({ label, value, secret }: { label: string; value: string; secret?: boolean }) {
  const [shown, setShown] = useState(!secret);
  const [copied, setCopied] = useState(false);
  const copy = () => {
    void navigator.clipboard?.writeText(value).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    });
  };
  return (
    <Field label={label}>
      <div style={{ display: "flex", gap: 6 }}>
        <TextInput value={shown ? value : "••••••••••••••••"} readOnly aria-label={label} style={{ flex: 1, fontFamily: "var(--font-mono, monospace)" }} />
        {secret && (
          <Button variant="ghost" onClick={() => setShown(s => !s)} aria-pressed={shown}>
            {shown ? "Hide" : "Show"}
          </Button>
        )}
        <Button variant="ghost" leadingIcon={copied ? <Check size={14} /> : undefined} onClick={copy}>
          {copied ? "Copied" : "Copy"}
        </Button>
      </div>
    </Field>
  );
}

const STEPS: Record<string, string> = {
  Claude: "In Claude: Settings → Connectors → Add custom connector. Enter the URL, then under Advanced settings the client ID and secret below, and connect.",
  ChatGPT: "In ChatGPT: Settings → Apps & Connectors → Advanced → turn on developer mode, then create a connector with the URL and OAuth, entering the client ID and secret below.",
};

export function ChatConnectorDialog({ open, onClose }: { open: boolean; onClose: () => void }) {
  const { data, isLoading, error } = useConnectorInfo();
  return (
    <Dialog open={open} onClose={onClose} title="Use your models in ChatGPT and Claude" width={520}>
      {isLoading && <p style={{ fontSize: 12, margin: 0 }}>Loading…</p>}
      {error && <p className="mvx-admin-error">{(error as Error).message}</p>}
      {data && !data.enabled && (
        <InlineAlert tone="info">The chat connector is not switched on for this deployment.</InlineAlert>
      )}
      {data?.enabled && (
        <div style={{ display: "flex", flexDirection: "column", gap: 12 }}>
          <p style={{ fontSize: 12, margin: 0, color: "var(--color-text-muted)" }}>
            Ask ChatGPT or Claude about your grids and records and get tables, charts and reports in the conversation, or
            ask it to enter values or update records for you. You sign in with your own maverickbuilds.app account and the
            connection works on each model&apos;s active revision, reading and changing only what your access allows. The
            chat asks you before it changes anything, unless you told it not to. If you connected before changes were possible,
            connect again to allow them.
          </p>
          <CopyField label="Connector URL" value={data.url ?? ""} />
          {data.hosts.map(host => (
            <div key={host.client_id} style={{ display: "flex", flexDirection: "column", gap: 8 }}>
              <strong style={{ fontSize: 13 }}>{host.name}</strong>
              {STEPS[host.name] && <p style={{ fontSize: 12, margin: 0 }}>{STEPS[host.name]}</p>}
              <CopyField label={`${host.name} client ID`} value={host.client_id} />
              {host.client_secret
                ? <CopyField label={`${host.name} client secret`} value={host.client_secret} secret />
                : <InlineAlert tone="warning">The {host.name} client secret is not configured on this deployment yet.</InlineAlert>}
            </div>
          ))}
          <YourConnections />
        </div>
      )}
    </Dialog>
  );
}

/**
 * The chat hosts this person connected, each with Disconnect (O043): someone
 * who lost a device, or connected the wrong account, ends the connection
 * here rather than only in the chat app.
 */
function YourConnections() {
  const qc = useQueryClient();
  const { confirm, confirmElement } = useConfirm();
  const list = useQuery({ queryKey: ["connector-connections"], queryFn: api.listConnectorConnections });
  const end = useMutation({
    mutationFn: (clientId: string) => api.endConnectorConnection(clientId),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["connector-connections"] }),
  });
  if (list.isLoading) return null;
  if (list.error) return <p className="mvx-admin-error">{(list.error as Error).message}</p>;
  if (!list.data?.available) return null;
  const connections = list.data.connections;
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: 8 }}>
      <strong style={{ fontSize: 13 }}>Your connections</strong>
      {connections.length === 0 && <p style={{ fontSize: 12, margin: 0 }}>You have not connected ChatGPT or Claude.</p>}
      {connections.map((c) => {
        const since = `Connected ${new Date(c.connected_at).toLocaleDateString()}`;
        const reach = c.writes ? "reads and changes data" : "reads data";
        return (
          <div key={c.client_id} style={{ display: "flex", alignItems: "center", gap: 8, fontSize: 12 }}>
            <span style={{ flex: 1 }}>{`${c.host} · ${since} · ${reach}`}</span>
            <Button
              size="sm"
              variant="ghost"
              aria-label={`Disconnect ${c.host}`}
              disabled={end.isPending}
              onClick={() => confirm({
                title: `Disconnect ${c.host}?`,
                body: `${c.host} stops reaching your models within minutes. Connect again from ${c.host} to use it again.`,
                confirmLabel: "Disconnect",
                onConfirm: () => end.mutate(c.client_id),
              })}
            >
              Disconnect
            </Button>
          </div>
        );
      })}
      {end.isError && <p className="mvx-admin-error" role="alert">{`Not disconnected: ${(end.error as Error).message}`}</p>}
      {confirmElement}
    </div>
  );
}
