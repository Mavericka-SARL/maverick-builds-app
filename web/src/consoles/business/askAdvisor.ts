import type { AdvisorAskContext } from "../../api/client";

// A widget's "Ask the AI Advisor" (stage 7) opens the chat page with the
// widget's context: an event the business console listens for, so a widget
// needs no route to the page.
export const ASK_ADVISOR_EVENT = "mvx:ask-advisor";

export function askAdvisor(context: AdvisorAskContext) {
  window.dispatchEvent(new CustomEvent<AdvisorAskContext>(ASK_ADVISOR_EVENT, { detail: context }));
}
