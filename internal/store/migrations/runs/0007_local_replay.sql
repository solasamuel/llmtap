-- Run store, schema v7.
--
-- dispatch_order is the order a run's cases were sent in: default (by
-- case id) or prefix (grouped by prompt fingerprint, then by request).
-- free marks a result that cost nothing because its route is free, as
-- opposed to one whose price happens to come to zero.
ALTER TABLE runs ADD COLUMN dispatch_order TEXT NOT NULL DEFAULT 'default';
ALTER TABLE results ADD COLUMN free INTEGER NOT NULL DEFAULT 0;
