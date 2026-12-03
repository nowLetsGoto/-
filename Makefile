# Makefile · Dandelion 统一编排入口
# 职责：契约生成 / 本地开发 / 前后端构建 / 测试 / 容器起停的唯一入口。
# 输入：.env（可选环境变量）、api/openapi.yaml、web/、server/、deploy/。
# 输出：web/src/api/schema.d.ts、server/public/、bin/dandelion。
# 边界：不承载业务逻辑；构建顺序「前端产物 → Go 编译」不可颠倒（//go:embed public/* 需要产物先存在）。

-include .env
export DATABASE_URL PUBLIC_BASE_URL PORT HOST STORAGE_DIR MAX_UPLOAD_MB GO_ENV VITE_API_BASE ADMIN_USERNAME ADMIN_PASSWORD AUTH_SECRET R2_ACCOUNT_ID R2_ACCESS_KEY_ID R2_SECRET_ACCESS_KEY R2_BUCKET R2_PUBLIC_BASE_URL

DEPLOY_STATE_FILE ?= $(CURDIR)/bin/deploy-state.json
DEPLOY_NPM_CACHE ?= $(if $(RUNNER_TEMP),$(RUNNER_TEMP),$(CURDIR)/bin)/dandelion-npm-cache
export DEPLOY_STATE_FILE

.PHONY: gen\:api dev dev-web build deploy test lint up down ci-prepare \
	deploy-init deploy-build deploy-publish deploy-verify-local deploy-verify-public \
	deploy-finish deploy-notify-triggered deploy-notify-start deploy-notify-publish deploy-notify-finish

# 契约变更时重生成前端类型；生成物入库，前端 dev 不需要 Go、后端 build 不需要 Node。
gen\:api:
	cd web && npx openapi-typescript ../api/openapi.yaml -o src/api/schema.d.ts

# 先在 server/ 编译、再回仓库根运行，使 ./storage 始终指向根目录下同一份数据目录。
dev:
	@cd server && go build -o ../bin/dev-server ./cmd/server
	@( ./bin/dev-server ) & ( npm --prefix web run dev ) & trap 'kill 0' INT TERM; wait

# 只启动本地前端；VITE_API_BASE 指定要联调的后端，留空时仍代理到本地 :10088。
dev-web:
	npm --prefix web run dev -- --port 5173 --strictPort

build:
	npm --prefix web run build
	cd server && CGO_ENABLED=0 go build -o ../bin/dandelion ./cmd/server

# 完整发布复用流水线各目标；顺序调用防止 make -j 把构建与替换并发执行。
# 服务缺失、依赖不健康或公网不可访问均判失败；本地执行不发送飞书消息。
deploy:
	@$(MAKE) deploy-init
	@$(MAKE) ci-prepare
	@$(MAKE) deploy-build
	@$(MAKE) deploy-publish
	@$(MAKE) deploy-verify-local
	@$(MAKE) deploy-verify-public
	@$(MAKE) deploy-finish

deploy-init:
	@python3 scripts/deploy_state.py init

ci-prepare:
	@python3 scripts/deploy_runtime.py prepare
	HUSKY=0 npm_config_cache="$(DEPLOY_NPM_CACHE)" npm --prefix web ci
	@python3 scripts/deploy_state.py passed prepare

deploy-build:
	@python3 scripts/deploy_state.py begin build
	@npm_config_cache="$(DEPLOY_NPM_CACHE)" $(MAKE) build
	@python3 scripts/deploy_state.py passed build

deploy-publish:
	@python3 scripts/deploy_runtime.py publish

deploy-verify-local:
	@python3 scripts/deploy_verify.py local

deploy-verify-public:
	@python3 scripts/deploy_verify.py public

deploy-finish:
	@python3 scripts/deploy_state.py finish

deploy-notify-triggered:
	@python3 scripts/deploy_state.py init-event
	@python3 scripts/deploy_notify.py started

deploy-notify-start:
	@python3 scripts/deploy_notify.py started

deploy-notify-publish:
	@python3 scripts/deploy_notify.py deploying

deploy-notify-finish:
	@python3 scripts/deploy_notify.py finished

test:
	cd server && go test ./...

# 前端静态检查：ESLint（TS/TSX）+ Stylelint（CSS）。格式由 prettier 在提交时统一处理。
lint:
	npm --prefix web run lint

up:
	docker compose -f deploy/docker-compose.yml up -d --build

down:
	docker compose -f deploy/docker-compose.yml down
