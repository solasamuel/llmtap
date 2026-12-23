-- Golden store, schema v7.
--
-- Each case records the agent that sent it, when the request carried a
-- valid agent label or its route gives one. '' is a case without one.
ALTER TABLE cases ADD COLUMN agent TEXT NOT NULL DEFAULT '';
CREATE INDEX cases_agent ON cases (agent);
