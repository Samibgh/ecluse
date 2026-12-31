-- name: ventes_par_region
-- description: CA mensuel par région
-- params:
--   pays: { type: varchar, required: true }
--   depuis: { type: date, default: "2026-01-01" }
-- roles: [consumer, analyst]
-- cache_ttl: 10m
SELECT region, date_trunc('month', jour) AS mois, sum(montant) AS ca
FROM uc.ventes.commandes
WHERE pays = $pays AND jour >= $depuis
GROUP BY ALL ORDER BY ALL;
