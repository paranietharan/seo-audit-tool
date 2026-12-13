-include .env

POSTGRES_USER ?= postgres
POSTGRES_DB ?= seo_audit
COMPOSE := $(shell docker compose version >/dev/null 2>&1 && echo "docker compose" || echo "docker-compose")

.PHONY: help db-up db-down up down migrate up-migrate down-migrate

help:
	@echo "Available targets:"
	@echo "  make db-up         Start PostgreSQL and Redis"
	@echo "  make db-down       Stop and remove PostgreSQL and Redis containers"
	@echo "  make up            Start database, Redis, and all services"
	@echo "  make down          Stop and remove all containers"
	@echo "  make migrate       Wait for PostgreSQL and apply SQL migrations"
	@echo "  make up-migrate    Start DB, run migrations, and start all services"
	@echo "  make down-migrate  Stop all containers and remove volumes"

db-up:
	$(COMPOSE) up -d postgres redis

db-down:
	$(COMPOSE) stop postgres redis
	$(COMPOSE) rm -f postgres redis

up:
	$(COMPOSE) up -d --build

down:
	$(COMPOSE) down

migrate:
	@until $(COMPOSE) exec -T postgres pg_isready -U "$(POSTGRES_USER)" -d "$(POSTGRES_DB)" >/dev/null 2>&1; do \
		echo "Waiting for postgres..."; \
		sleep 1; \
	done
	@for f in migrations/*.sql; do \
		echo "Applying $$f..."; \
		$(COMPOSE) exec -T postgres psql -v ON_ERROR_STOP=1 -U "$(POSTGRES_USER)" -d "$(POSTGRES_DB)" < "$$f"; \
	done

up-migrate: db-up migrate
	$(COMPOSE) up -d --build audit-service report-service api-service

down-migrate:
	$(COMPOSE) down -v --remove-orphans
