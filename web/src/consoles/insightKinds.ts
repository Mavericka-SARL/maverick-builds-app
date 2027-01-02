import type { AdvisorInsight } from "../api/client";

export type InsightKind = AdvisorInsight["kind"];

/** The kinds of finding, in plain words (owner, 2027-01-01: "tell me about
 *  each type … it should be easily understood"). The AI Advisor is told the
 *  same (internal/gateway/advisor_insights.go, insightKindsHelp). */
export const INSIGHT_KINDS: { id: InsightKind; label: string; help: string }[] = [
  { id: "fact", label: "Fact", help: "Already true in the data: an actual, a plan value, or a change someone made." },
  { id: "forecast", label: "Forecast", help: "What a forecast the AI Advisor ran expects to happen, with how accurate it has been." },
  { id: "hypothesis", label: "Hypothesis", help: "What may be so: the evidence for it, and what would confirm or rule it out." },
  { id: "risk", label: "Risk", help: "Something that could go wrong against the plan or a goal, and by how much." },
  { id: "recommendation", label: "Recommendation", help: "Something to do, often with a proposal to approve." },
];

export const kindOf = (id: string) => INSIGHT_KINDS.find(k => k.id === id);
