/** The AI providers the gateway can build (internal/gateway/ai_handler.go,
 *  buildProvider; the AI Advisor's internal/advisor/providers.go), by their
 *  names: one list for the AI Developer's, the tenant's and the AI Advisor's
 *  key settings (owner, 2027-01-01: the AI Advisor's showed "openai" only). */
export const AI_PROVIDERS = [
  { value: "openai", label: "OpenAI" },
  { value: "anthropic", label: "Anthropic (Claude)" },
  { value: "google", label: "Google (Gemini)" },
  { value: "mistral", label: "Mistral" },
  { value: "deepseek", label: "DeepSeek" },
];

export const providerLabel = (value: string) => AI_PROVIDERS.find(p => p.value === value)?.label ?? value;
