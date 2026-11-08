"""A Flask app; Railpack serves it with gunicorn on $PORT."""

import platform

from flask import Flask

app = Flask(__name__)


@app.get("/")
def index():
    return f"<h1>Hello from Flask on Python {platform.python_version()}</h1><p>Deployed on tarmac.</p>"
