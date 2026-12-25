-- The member tag last set on the agents' number in a group: the agent's
-- name, shown beside its messages. Kept so it is sent again only when the
-- name changes, and cleared when the chat is unlinked.
ALTER TABLE routes ADD COLUMN tag TEXT NOT NULL DEFAULT '';
