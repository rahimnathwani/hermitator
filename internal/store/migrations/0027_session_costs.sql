-- cost_total held only Claude Code's running total for a session; other
-- harnesses report per turn, and now add each turn's cost to it. Fill it
-- in for their past sessions from the turns recorded under them.
UPDATE agent_sessions SET cost_total = COALESCE((
    SELECT SUM(t.cost_usd) FROM turns t
    WHERE t.agent_id = agent_sessions.agent_id AND t.session_id = agent_sessions.session_id), 0)
WHERE harness != 'claude';
