.PHONY: build test run docker-up docker-down tidy

build:
	go build -o bin/gateway ./cmd/gateway

tidy:
	go mod tidy

test:
	go test ./...

run: build
	@if [ -f "$(CURDIR)/.env" ]; then \
	  ENV_FILE="$(CURDIR)/.env" go run ./cmd/gateway; \
	else \
	  JWT_SECRET=$${JWT_SECRET:-dev-secret-xxx} \
	  S3_ACCESS_KEY=$${S3_ACCESS_KEY:-gateway} \
	  S3_SECRET_KEY=$${S3_SECRET_KEY:-gateway-secret} \
	  BUCKET_UPLOADS_ENDPOINT=$${BUCKET_UPLOADS_ENDPOINT:-http://localhost:9000} \
	  BUCKET_UPLOADS_ACCESSKEY=$${BUCKET_UPLOADS_ACCESSKEY:-rustfsadmin} \
	  BUCKET_UPLOADS_SECRETKEY=$${BUCKET_UPLOADS_SECRETKEY:-rustfsadmin} \
	  BUCKET_UPLOADS_CDNDOMAIN=$${BUCKET_UPLOADS_CDNDOMAIN:-http://localhost:8081/uploads} \
	  BUCKET_UPLOADS_USESSL=$${BUCKET_UPLOADS_USESSL:-false} \
	  go run ./cmd/gateway; \
	fi

docker-up:
	docker compose --env-file .env -f docker/docker-compose.yml up -d --build

docker-down:
	docker compose --env-file .env -f docker/docker-compose.yml down
