FROM python:3.14-slim-trixie

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1
WORKDIR /app
COPY *.py ./
COPY scripts/ ./scripts/
RUN chmod 0555 /app /app/scripts && chmod 0444 /app/*.py /app/scripts/*

USER 10001:10001
EXPOSE 8787
ENTRYPOINT ["sh", "-c", "umask 077 && exec python /app/bot.py \"$@\"", "tgbot"]
