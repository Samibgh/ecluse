-- name: top_produits
-- description: Les produits les plus vendus par chiffre d'affaires
-- params:
--   limite: { type: integer, default: "10", description: "Nombre de produits" }
-- roles: [consumer, analyst]
-- cache_ttl: 10m
SELECT p.nom AS produit, p.categorie, sum(c.quantite) AS quantite, sum(c.montant) AS ca
FROM demo.ventes.commandes c
JOIN demo.ventes.produits p ON p.id = c.produit_id
GROUP BY ALL
ORDER BY ca DESC
LIMIT $limite;
