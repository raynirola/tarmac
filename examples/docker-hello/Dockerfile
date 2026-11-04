FROM python:3.13-alpine
WORKDIR /app
COPY index.html .
# neocloud sets $PORT; the app must listen on it.
CMD ["sh", "-c", "python -m http.server ${PORT}"]
