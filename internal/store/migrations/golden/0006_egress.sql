-- Golden store, schema v6.
--
-- Where a case may be sent. A case captured through a route marked
-- private is 'local': whatever the mode, it is never replayed against or
-- judged by a host that is not local. Every other case is 'any'.
ALTER TABLE cases ADD COLUMN egress TEXT NOT NULL DEFAULT 'any';
