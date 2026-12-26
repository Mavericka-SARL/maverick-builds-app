-- A tenant's AI switch (docs/AI_KEYS.md): its administrators turn AI off, or
-- allow it through chosen providers only. Every AI path asks it: the
-- assistant, the keys people and the tenant may store and test, and the chat
-- connector's hosts. No row is "on", what every tenant had before. In the
-- tenant's own database.
CREATE TABLE ai_assistant.tenant_ai_policy (
    customer_id UUID PRIMARY KEY REFERENCES core.customer(id) ON DELETE CASCADE,
    mode        TEXT NOT NULL CHECK (mode IN ('on', 'off', 'only')),
    -- with 'only': the providers allowed, by their names in the console
    -- (openai, anthropic, google, mistral, deepseek)
    providers   TEXT[] NOT NULL DEFAULT '{}',
    updated_by  UUID,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
