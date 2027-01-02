import { useSyncExternalStore } from "react";
import { useQuery } from "@tanstack/react-query";
import { api, dismissSelectionReplaced, SELECTION_REPLACED_EVENT, selectionReplaced } from "../api/client";
import { Button, InlineAlert, Txt } from "../ui";

function subscribe(onChange: () => void) {
  window.addEventListener(SELECTION_REPLACED_EVENT, onChange);
  return () => window.removeEventListener(SELECTION_REPLACED_EVENT, onChange);
}

/**
 * A line at the top of the console when the application or model the person
 * had open is gone (deleted, their access ended, the database rebuilt) and
 * the console opened another in its place (api/client.ts), naming the one
 * now open, until they close it.
 */
export function SelectionReplacedBanner({ appId, modelId }: { appId?: string; modelId?: string }) {
  const replaced = useSyncExternalStore(subscribe, selectionReplaced);
  const { data: apps = [] } = useQuery({ queryKey: ["apps"], queryFn: api.getApps, enabled: replaced !== "" });
  if (!replaced) return null;
  const app = apps.find((a) => a.id === appId);
  const model = app?.models?.find((m) => m.id === modelId);
  const now = replaced === "application"
    ? (app ? `This is ${app.name}${model ? `, model ${model.name}` : ""}.` : "")
    : (model ? `This is ${model.name}${app ? ` in ${app.name}` : ""}.` : "");
  return (
    <div data-testid="selection-replaced-banner" style={{ marginBottom: 12 }}>
      <InlineAlert tone="warning">
        <strong>{replaced === "application" ? "The application you had open is not available." : "The model you had open is not available."}</strong>{" "}
        <Txt>{`It was removed, or you can no longer open it. ${now}`}</Txt>{" "}
        <Button size="sm" variant="secondary" onClick={dismissSelectionReplaced}>OK</Button>
      </InlineAlert>
    </div>
  );
}
