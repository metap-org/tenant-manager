-- The address a pending signup asked for (hand-written like the table, see 0002_signups).

ALTER TABLE "tm"."tm_signups" ADD COLUMN IF NOT EXISTS hostname text;
