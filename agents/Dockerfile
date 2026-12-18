FROM python:3.12-slim-bookworm
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
WORKDIR /app
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY agents/requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY agents/*.py agents/
RUN mkdir /models /repositories && chown 65532:65532 /models /repositories
USER 65532:65532
CMD ["uvicorn", "agents.app:app", "--host", "0.0.0.0", "--port", "8000"]
