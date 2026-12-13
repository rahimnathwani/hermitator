-- A user's provider may serve some models on another API than its own,
-- as services that sell both Claude and open models do: Claude on
-- Anthropic's Messages API, the rest on OpenAI's. Space-separated
-- "ID=API" pairs, for the models that differ.
ALTER TABLE providers ADD COLUMN model_apis TEXT NOT NULL DEFAULT '';
