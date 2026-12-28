FROM python:3.12-slim@sha256:6b5f5c2e2b54d8a556a41b2e6a416a40c028a2e6d04d6c4d5d2b1c1f40f2a101

RUN groupadd -g 1000 appuser && useradd -m -u 1000 -g 1000 appuser
WORKDIR /app
COPY app.py /app/app.py
RUN chown -R 1000:1000 /app && chmod 0755 /app/app.py
USER 1000:1000
