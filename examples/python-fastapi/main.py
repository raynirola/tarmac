"""A FastAPI app; Railpack serves it with uvicorn on $PORT."""

import platform

from fastapi import FastAPI
from fastapi.responses import HTMLResponse

app = FastAPI()


@app.get("/", response_class=HTMLResponse)
def index():
    return f"<h1>Hello from FastAPI on Python {platform.python_version()}</h1><p>Deployed on tarmac.</p>"
