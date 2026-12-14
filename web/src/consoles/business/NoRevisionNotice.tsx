import { EmptyState } from "../../ui";

/**
 * A model with no revision yet (/api/demo's no_revision, O238): one a tenant
 * admin made, which no developer has started. It used to read "Cannot reach
 * gateway" with no way back; the Models tab, which needs no model, switches.
 */
export function NoRevisionNotice({ onModels }: { onModels: () => void }) {
  return (
    <EmptyState
      label="This model has no revision yet: a developer starts it. Until then, choose another model."
      action="Choose another model"
      onAction={onModels}
    />
  );
}
