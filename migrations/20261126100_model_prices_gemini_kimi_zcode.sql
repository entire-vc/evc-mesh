-- +goose Up

-- API list prices for the fleet models the 20261119800 seed left without a
-- price, so the default "≈ $ by API price" figure of the agent usage analytics
-- also covers agy (Gemini), kimi and zcode. Same valuation baseline as the
-- seed (valid_from 2026-08-20, the start of the 90-day reporting window, not a
-- provider release date); rates are USD per million tokens, snapshot of the
-- official standard price lists checked 2026-11-25.
--
--   gemini-4-neon-high, gemini-4-hydrogen-medium (google): the -high/-medium
--     suffix is the thinking level of one model, the price is the model's.
--     Gemini has implicit caching only: cache reads are billed, there is no
--     cache write charge, so cache_write is 0 (not NULL, which would leave
--     every hour with cache writes unpriced). No 1-hour write tier: NULL.
--   kimi (moonshot): a harness label, the runner does not report the model.
--     Priced as kimi-k3.1-pro, the model the leads and reviewers run on and
--     that carries most kimi turns; 2.00 is the 5-minute cache write, 4.00
--     the 1-hour one.
--   zcode (zai): the glm-zcode harness pins MODEL=glm-5.3, so the label
--     takes the glm-5.3 row of the seed. The list gives no cache write rate:
--     NULL, an hour with cache writes stays without a sum.
INSERT INTO model_prices
    (model, provider, valid_from, input_per_mtok, output_per_mtok,
     cache_read_per_mtok, cache_write_per_mtok, cache_write_1h_per_mtok, source_url)
VALUES
    ('gemini-4-neon-high', 'google', '2026-08-20T00:00:00Z', 3.00, 15.00, 0.15, 0, NULL, 'https://ai.google.dev/gemini-api/docs/pricing'),
    ('gemini-4-hydrogen-medium', 'google', '2026-08-20T00:00:00Z', 1.50, 7.50, 0.075, 0, NULL, 'https://ai.google.dev/gemini-api/docs/pricing'),
    ('kimi', 'moonshot', '2026-08-20T00:00:00Z', 2.00, 10.00, 0.20, 2.00, 4.00, 'https://platform.kimi.ai/docs/pricing/chat'),
    ('zcode', 'zai', '2026-08-20T00:00:00Z', 1.4, 4.4, 0.26, NULL, NULL, 'https://docs.z.ai/guides/overview/pricing');

-- The price is applied only to turns with a full cache split (cache_read and
-- cache_write known). Gemini turns came with cache_read and no cache_write;
-- for Gemini that missing value is a known 0 (no cache write charge), so
-- record it and rebuild the google hours from the journal. Turns without a
-- cache_read stay as they are: their split is genuinely unknown.
-- Lock order matches the report path (journal, then hours) and keeps a
-- concurrent report from adding a google hour between the delete and the
-- rebuild.
LOCK TABLE agent_usage_turns IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE agent_usage_hourly IN SHARE ROW EXCLUSIVE MODE;
UPDATE agent_usage_turns SET cache_write = 0
 WHERE provider = 'google' AND cache_read IS NOT NULL AND cache_write IS NULL;
DELETE FROM agent_usage_hourly WHERE provider = 'google';
SELECT agent_usage_hourly_add(ARRAY(SELECT id FROM agent_usage_turns WHERE provider = 'google'));

-- +goose Down

-- The cache_write = 0 backfill is kept: it is a fact about Gemini billing,
-- not a consequence of the price rows, and the runner reports the same 0 for
-- new turns. Without the price rows those turns are unpriced again anyway.
DELETE FROM model_prices
 WHERE valid_from = '2026-08-20T00:00:00Z'
   AND model IN ('gemini-4-neon-high', 'gemini-4-hydrogen-medium', 'kimi', 'zcode');
