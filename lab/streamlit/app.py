import os

import pyarrow as pa
import requests
import streamlit as st

API = os.environ.get("ECLUSE_URL", "http://ecluse:8080")
API_KEY = os.environ.get("API_KEY", "")  # unused in the lab (dev mode, no auth)


@st.cache_data(ttl=300)
def ventes(pays: str):
    headers = {"Accept": "application/vnd.apache.arrow.stream"}
    if API_KEY:
        headers["Authorization"] = f"Bearer {API_KEY}"
    r = requests.get(
        f"{API}/api/v1/endpoints/ventes_par_region",
        params={"pays": pays},
        headers=headers,
        timeout=60,
    )
    r.raise_for_status()
    return pa.ipc.open_stream(r.content).read_all().to_pandas()


st.title("Ventes par region")
pays = st.selectbox("Pays", ["FR", "DE", "ES", "IT", "BE"])
df = ventes(pays)
st.caption(f"{len(df)} lignes (Arrow, mises en cache 5 min)")
st.line_chart(df.pivot(index="mois", columns="region", values="ca"))
st.dataframe(df)
