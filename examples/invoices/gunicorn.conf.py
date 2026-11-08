# Read by gunicorn from the working directory (Railpack starts `gunicorn main:app`).
# One process with a few threads keeps memory low on 256 MB.
workers = 1
worker_class = "gthread"
threads = 4
timeout = 30
accesslog = "-"
