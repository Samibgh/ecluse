"""Seed the lab: Delta tables on the shared volume, registered in Unity Catalog OSS.

Idempotent: when the three tables are already registered and present on disk the
script exits at once; otherwise it recreates everything cleanly.
"""
import datetime as dt
import os
import random
import shutil
import sys
import time

import pyarrow as pa
import requests
from deltalake import write_deltalake

UC = os.environ.get("UC_URL", "http://unitycatalog:8080").rstrip("/") + "/api/2.1/unity-catalog"
DATA = os.environ.get("DATA_DIR", "/lab/data")
CATALOG, SCHEMA = "demo", "ventes"
N_ORDERS, N_PRODUCTS, N_CLIENTS = 300_000, 200, 5_000
SEED = 42

REGIONS = {
    "FR": ["Ile-de-France", "Occitanie", "Bretagne", "Auvergne-Rhone-Alpes"],
    "DE": ["Bayern", "Berlin", "Hessen"],
    "ES": ["Cataluna", "Madrid", "Andalucia"],
    "IT": ["Lombardia", "Lazio", "Veneto"],
    "BE": ["Bruxelles", "Flandre", "Wallonie"],
}
CATEGORIES = ["Maison", "Sport", "Jardin", "Jeux", "Cuisine", "Bureau"]
SEGMENTS = ["Particulier", "Pro", "Entreprise"]

# pyarrow type -> (Unity type_name, Spark-style type)
TYPES = {
    pa.int64(): ("LONG", "long"),
    pa.float64(): ("DOUBLE", "double"),
    pa.string(): ("STRING", "string"),
    pa.date32(): ("DATE", "date"),
}


def wait_unity(timeout=180):
    deadline = time.time() + timeout
    while True:
        try:
            if requests.get(f"{UC}/catalogs", timeout=5).ok:
                return
        except requests.RequestException:
            pass
        if time.time() > deadline:
            sys.exit("Unity Catalog did not become healthy in time")
        time.sleep(2)


def table_path(name):
    return f"{DATA}/{SCHEMA}/{name}"


def registered(name):
    return requests.get(f"{UC}/tables/{CATALOG}.{SCHEMA}.{name}", timeout=10).status_code == 200


def build():
    rng = random.Random(SEED)
    produits = pa.table({
        "id": pa.array(range(1, N_PRODUCTS + 1), pa.int64()),
        "nom": pa.array([f"Produit {i:03d}" for i in range(1, N_PRODUCTS + 1)], pa.string()),
        "categorie": pa.array([rng.choice(CATEGORIES) for _ in range(N_PRODUCTS)], pa.string()),
        "prix": pa.array([round(rng.uniform(3, 400), 2) for _ in range(N_PRODUCTS)], pa.float64()),
    })
    prix = produits["prix"].to_pylist()
    clients = pa.table({
        "id": pa.array(range(1, N_CLIENTS + 1), pa.int64()),
        "segment": pa.array([rng.choice(SEGMENTS) for _ in range(N_CLIENTS)], pa.string()),
        "pays": pa.array([rng.choice(list(REGIONS)) for _ in range(N_CLIENTS)], pa.string()),
    })
    start, span = dt.date(2025, 6, 1), (dt.date(2026, 11, 30) - dt.date(2025, 6, 1)).days
    cols = {k: [] for k in ("id", "jour", "pays", "region", "produit_id", "client_id", "quantite", "montant")}
    for i in range(1, N_ORDERS + 1):
        pays = rng.choice(list(REGIONS))
        pid, qte = rng.randint(1, N_PRODUCTS), rng.randint(1, 5)
        cols["id"].append(i)
        cols["jour"].append(start + dt.timedelta(days=rng.randint(0, span)))
        cols["pays"].append(pays)
        cols["region"].append(rng.choice(REGIONS[pays]))
        cols["produit_id"].append(pid)
        cols["client_id"].append(rng.randint(1, N_CLIENTS))
        cols["quantite"].append(qte)
        cols["montant"].append(round(prix[pid - 1] * qte, 2))
    schema = pa.schema([("id", pa.int64()), ("jour", pa.date32()), ("pays", pa.string()),
                        ("region", pa.string()), ("produit_id", pa.int64()),
                        ("client_id", pa.int64()), ("quantite", pa.int64()), ("montant", pa.float64())])
    commandes = pa.table(cols, schema=schema)
    return {"commandes": commandes, "produits": produits, "clients": clients}


def register(name, table):
    columns = []
    for pos, field in enumerate(table.schema):
        type_name, spark = TYPES[field.type]
        columns.append({
            "name": field.name, "type_name": type_name, "type_text": spark,
            "type_json": '{"name":"%s","type":"%s","nullable":true,"metadata":{}}' % (field.name, spark),
            "position": pos, "nullable": True,
        })
    body = {
        "name": name, "catalog_name": CATALOG, "schema_name": SCHEMA,
        "table_type": "EXTERNAL", "data_source_format": "DELTA",
        "columns": columns, "storage_location": f"file://{table_path(name)}",
    }
    r = requests.post(f"{UC}/tables", json=body, timeout=30)
    if not r.ok:
        sys.exit(f"registering {name} failed: {r.status_code} {r.text}")


def main():
    wait_unity()
    names = ["commandes", "produits", "clients"]
    if all(registered(n) and os.path.isdir(table_path(n) + "/_delta_log") for n in names):
        print("seed: tables already present, nothing to do")
        return
    # Clean (re)creation.
    for n in names:
        requests.delete(f"{UC}/tables/{CATALOG}.{SCHEMA}.{n}", timeout=30)
    shutil.rmtree(f"{DATA}/{SCHEMA}", ignore_errors=True)
    for path, body in (("catalogs", {"name": CATALOG}),
                       ("schemas", {"name": SCHEMA, "catalog_name": CATALOG})):
        r = requests.post(f"{UC}/{path}", json=body, timeout=30)
        if not r.ok and r.status_code != 409 and "ALREADY_EXISTS" not in r.text:
            sys.exit(f"creating {path} failed: {r.status_code} {r.text}")
    for name, table in build().items():
        os.makedirs(table_path(name), exist_ok=True)
        write_deltalake(table_path(name), table, mode="overwrite")
        register(name, table)
        print(f"seed: {name} ({table.num_rows} rows)")
    os.system(f"chmod -R a+rX {DATA}")


main()
