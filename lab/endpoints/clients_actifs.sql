-- name: clients_actifs
-- description: Nombre de clients ayant commande depuis une date, par segment
-- params:
--   depuis: { type: date, default: "2026-01-01", description: "Date de debut incluse" }
-- roles: [analyst, admin]
-- cache_ttl: 5m
SELECT cl.segment, count(DISTINCT c.client_id) AS clients_actifs
FROM demo.ventes.commandes c
JOIN demo.ventes.clients cl ON cl.id = c.client_id
WHERE c.jour >= $depuis
GROUP BY ALL ORDER BY ALL;
