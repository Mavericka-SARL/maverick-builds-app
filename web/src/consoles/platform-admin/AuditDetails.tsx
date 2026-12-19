import type { AdminAuditEvent } from "../../api/client";
import { Txt } from "../../ui";

/** One audit event in full, under its row: the table itself keeps to a line each. */
export function AuditDetails({ event: e }: { event: AdminAuditEvent }) {
  const facts: [string, string][] = [
    ["Role", e.actor_role],
    [e.resource_type ? `${e.resource_type} id` : "Resource id", e.resource_id],
    ["Revision id", e.revision_id],
    ...Object.entries(e.metadata ?? {}).map(([k, v]): [string, string] => [k, typeof v === "string" ? v : JSON.stringify(v)]),
  ];
  return (
    <dl className="mvx-audit-details">
      {facts.filter(([, v]) => v).map(([k, v], n) => (
        <div key={`${n}:${k}`}>
          <dt><Txt>{k}</Txt></dt>
          <dd><Txt>{v}</Txt></dd>
        </div>
      ))}
    </dl>
  );
}
