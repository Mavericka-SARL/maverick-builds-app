package advisor

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
)

// Provider builds the AI a turn runs with from the key the gateway handed
// over. OPENAI_BASE_URL, set on the service, sends OpenAI calls elsewhere: an
// OpenAI-compatible proxy of the operator's, or a stand-in for tests.
func Provider(name, apiKey string) (providers.Provider, error) {
	switch name {
	case "openai", "":
		if base := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")); base != "" {
			return providers.NewOpenAIAt(apiKey, base, &http.Client{Timeout: 5 * time.Minute}), nil
		}
		return providers.NewOpenAI(apiKey), nil
	case "anthropic":
		return providers.NewAnthropic(apiKey), nil
	case "mistral":
		return providers.NewOpenAICompatible(apiKey, "https://api.mistral.ai/v1", "mistral"), nil
	case "deepseek":
		return providers.NewOpenAICompatible(apiKey, "https://api.deepseek.com/v1", "deepseek"), nil
	case "google":
		return providers.NewOpenAICompatible(apiKey, "https://generativelanguage.googleapis.com/v1beta/openai", "google"), nil
	}
	return nil, fmt.Errorf("the AI Advisor does not know the provider %q", name)
}
