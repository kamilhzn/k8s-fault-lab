# probe 服务 Makefile
#
# 用 make 而不是记一堆 docker 命令，是为了让"我怎么构建的"可复现、可交付。
# 面试时能说清每个 target 干什么，比背命令强。

REGISTRY ?= localhost:5000
IMAGE    ?= $(REGISTRY)/probe
TAG      ?= v1
NS       ?= faultlab

.PHONY: help build image bad push deploy status logs port-forward clean test

help: ## 显示所有可用命令
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

build: ## 本地编译（验证代码能过）
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(TAG)" -o probe .

image: ## 构建镜像
	docker build --build-arg VERSION=$(TAG) -t $(IMAGE):$(TAG) .
	@echo "--- 镜像体积 ---"
	@docker images $(IMAGE):$(TAG) --format '{{.Repository}}:{{.Tag}}  {{.Size}}'

bad: ## 构建「反面教材」单阶段镜像，用于体积对比（面试素材）
	@printf 'FROM golang:1.23\nWORKDIR /src\nCOPY . .\nRUN go build -o probe .\nCMD ["./probe"]\n' > Dockerfile.bad
	docker build -f Dockerfile.bad -t $(IMAGE):bad .
	@echo "--- 对比 ---"
	@docker images $(IMAGE) --format '{{.Repository}}:{{.Tag}}  {{.Size}}'
	@rm -f Dockerfile.bad

push: ## 推送到本地仓库
	docker push $(IMAGE):$(TAG)

deploy: ## 部署到 k3s
	kubectl create namespace $(NS) --dry-run=client -o yaml | kubectl apply -f -
	sed 's|localhost:5000/probe:v1|$(IMAGE):$(TAG)|g' deploy.yaml | kubectl -n $(NS) apply -f -
	kubectl -n $(NS) rollout status deploy/probe --timeout=120s

status: ## 查看状态
	kubectl -n $(NS) get pods -o wide
	kubectl -n $(NS) get svc
	kubectl -n $(NS) get endpoints probe

logs: ## 跟踪日志
	kubectl -n $(NS) logs -f -l app=probe --tail=50

port-forward: ## 本地端口转发到 8080
	kubectl -n $(NS) port-forward svc/probe 8080:80

test: ## 冒烟测试（需先 port-forward）
	@echo "--- / ---";        curl -s localhost:8080/ | head -20
	@echo "--- /healthz ---"; curl -s localhost:8080/healthz
	@echo "--- /readyz ---";  curl -s -o /dev/null -w 'HTTP %{http_code}\n' localhost:8080/readyz
	@echo "--- /metrics ---"; curl -s localhost:8080/metrics

clean: ## 清理本地产物
	rm -f probe Dockerfile.bad
	docker rmi -f $(IMAGE):$(TAG) 2>/dev/null || true
