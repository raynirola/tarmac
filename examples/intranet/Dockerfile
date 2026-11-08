# Initech Intranet: Python standard library only, SQLite in $DATA_DIR (mount a volume at /data).
FROM python:3.12-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PORT=8080 \
    DATA_DIR=/data

RUN useradd --system --uid 10001 --home-dir /app --shell /usr/sbin/nologin initech \
    && mkdir -p /data \
    && chown initech:initech /data

WORKDIR /app
COPY app.py .

USER initech
EXPOSE 8080
CMD ["python", "app.py"]
