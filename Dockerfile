FROM golang:1.26.0 AS go-build
WORKDIR /src/wa
COPY wa/ ./
RUN go build -mod=vendor -o /out/wa-sidecar .

FROM python:3.12-slim
WORKDIR /app
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt
COPY bot ./bot
COPY db ./db
COPY --from=go-build /out/wa-sidecar ./wa-sidecar
ENV PYTHONUNBUFFERED=1
CMD ["sh", "-c", "exec uvicorn bot.app:app --host 0.0.0.0 --port ${PORT:-8000}"]
