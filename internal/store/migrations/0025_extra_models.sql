-- Models a user adds to one of hermitator's pi providers (openai-codex,
-- deepseek, openrouter, opencode-go) because the pi in their agents'
-- images does not list them yet. They reach pi through models.json.
CREATE TABLE extra_models (
    user_id    TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    provider   TEXT NOT NULL,
    models     TEXT NOT NULL,              -- space-separated
    model_apis TEXT NOT NULL DEFAULT '',   -- "ID=API" pairs, for models that name one
    PRIMARY KEY (user_id, provider)
);
