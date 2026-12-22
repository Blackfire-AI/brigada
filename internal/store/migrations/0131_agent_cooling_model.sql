-- 0131_agent_cooling_model: the model line named by the limit that set
-- agents.cooling_until, empty when the whole quota scope is cooling. It is
-- written in the same update as the deadline: a later deadline keeps its own
-- mark, a whole-scope limit that moves the deadline clears it, and a mark
-- whose deadline has passed has no effect. Resetting the agent clears both.
ALTER TABLE agents ADD COLUMN cooling_model TEXT NOT NULL DEFAULT '';
