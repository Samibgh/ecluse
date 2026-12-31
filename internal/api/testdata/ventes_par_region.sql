-- name: ventes_par_region
-- description: CA par région
-- params:
--   pays: { type: varchar, required: true }
--   depuis: { type: date, default: "2026-01-01" }
-- roles: [consumer, analyst]
-- cache_ttl: 10m
SELECT region, sum(ca)::BIGINT AS ca
FROM (VALUES
  ('FR', 'Nord', 10, DATE '2026-02-01'),
  ('FR', 'Sud', 5, DATE '2026-03-01'),
  ('DE', 'Ouest', 7, DATE '2026-02-15')
) t(pays, region, ca, jour)
WHERE pays = $pays AND jour >= $depuis
GROUP BY region ORDER BY region;
