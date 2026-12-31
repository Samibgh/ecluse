-- name: ventes_par_region
-- description: CA mensuel par region pour un pays
-- params:
--   pays: { type: varchar, required: true, description: "Code pays (FR, DE, ES, IT, BE)" }
--   depuis: { type: date, default: "2026-01-01", description: "Date de debut incluse" }
-- roles: [consumer, analyst]
-- cache_ttl: 10m
SELECT region, date_trunc('month', jour) AS mois, sum(montant) AS ca
FROM demo.ventes.commandes
WHERE pays = $pays AND jour >= $depuis
GROUP BY ALL ORDER BY ALL;
