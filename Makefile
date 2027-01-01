# Kiln 的本地构建。正常发布走 .kiln/workflows/release.yml；这里的 dist 用于应急构建（PLAN #21）。
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
MOD := github.com/hewenyu/kilnflow.dev
LDFLAGS := -s -w -X $(MOD)/internal/buildinfo.version=$(VERSION)
TARGETS := darwin/arm64 darwin/amd64 linux/arm64 linux/amd64 windows/amd64 windows/arm64
BINS := kiln-server kiln-runner kiln
# build 构建 cmd/ 下的全部命令（kiln-server、kiln-runner、kiln）。

.PHONY: build web test test-go test-web lint lint-go lint-coverage lint-web lint-docs fmt generate dist clean

# Dashboard 前端（web/，React + Primer）构建到 internal/server/web/ui/dist/，由 go:embed 内嵌进 kiln-server。
# build 不依赖它：没有构建前端时 kiln-server 的 Dashboard 显示提示页；发布（dist、release.yml、镜像）都先构建前端。
web: web/node_modules
	cd web && pnpm build

web/node_modules: web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml
	cd web && pnpm install --frozen-lockfile
	@touch web/node_modules

build:
	@mkdir -p dist/local
	go build -trimpath -ldflags '$(LDFLAGS)' -o dist/local/ ./cmd/...

test: test-go test-web

test-go:
	go vet ./...
	# 本地没有 KILN_TEST_DATABASE_URL 时用脚本启动一个共享 Postgres，避免每个包各起一个实例。
	.kiln/scripts/with-test-pg.sh go test -race ./...

test-web: web/node_modules
	cd web && pnpm test

lint: lint-go lint-web lint-docs

# golangci-lint 的版本由 tools/golangci/go.mod 锁定，用 go tool 运行（不用本机安装的版本）；规则见 .golangci.yml。
GOLANGCI_TOOL := -modfile=tools/golangci/go.mod golangci-lint
GOLANGCI_LINT := go tool $(GOLANGCI_TOOL)

# 按每个发布平台（TARGETS）分别检查：只在某个平台上编译的代码（syscall 结构的字段类型、构建标签）只有按那个平台检查才会
# 被发现。golangci-lint 为本机构建（go tool -n 给出它的路径；直接 GOOS=… go tool 会把它编译成目标平台的、无法执行），
# 再带目标平台的 GOOS、GOARCH 运行。
# 主平台跑完整 .golangci.yml；其余平台跑跨平台类型/syscall 规则集，并仅对含专属构建文件的包补跑完整规则集。
# 并发度按 GOMAXPROCS / KILN_CPU_COUNT / cgroup 配额（每 2 核 1 个实例，可用 LINT_JOBS 覆盖）自适应，详见 .kiln/scripts/lint-go.sh。
lint-go: lint-coverage
	@MOD='$(MOD)' TARGETS='$(TARGETS)' GOLANGCI_TOOL='$(GOLANGCI_TOOL)' LINT_JOBS='$(LINT_JOBS)' bash .kiln/scripts/lint-go.sh
	go mod tidy -diff

# 双向 CLI 覆盖门禁：核对 Dashboard.Register 全部路由、Server.Handler() 顶层路由、AdminService RPC 与 cmd/kiln 实现及帮助。
lint-coverage:
	go test -count=1 -run 'TestAdminCLICoverage|TestAdminCoverageDetects|TestCLICoverage' ./internal/archtest ./cmd/kiln

# 规则见 web/eslint.config.js，另外做类型检查
lint-web: web/node_modules
	cd web && pnpm lint

# 文档治理（scripts/governance/，只依赖 Node 内置模块）：字数预算、决策记录格式、Markdown 相对链接、路径到文档的归属配置。
# .claude/skills/、.agents/skills/ 是按 skills-lock.json 安装的第三方内容，不查它们内部的链接。
# 含 .git（含 worktree 文件）且存在 origin/master 时启用 --base 防退化检查；无 .git 的 CI 沙箱自动回退为静态全量校验。
GOVERNANCE := node scripts/governance
GOVERNANCE_BASE_ARGS = $(shell if [ -e .git ] && git rev-parse --verify --quiet origin/master >/dev/null 2>&1 && git merge-base origin/master HEAD >/dev/null 2>&1; then printf '%s' '--base origin/master'; fi)
lint-docs:
	$(GOVERNANCE)/verify-doc-budgets.mjs $(GOVERNANCE_BASE_ARGS)
	$(GOVERNANCE)/verify-agent-notes.mjs --warn-words 1200
	$(GOVERNANCE)/verify-md-links.mjs --exclude '.claude/skills/**' --exclude '.agents/skills/**'
	$(GOVERNANCE)/verify-governance-tree.mjs --append-only migrations --exclude '.claude/skills/**' --exclude '.agents/skills/**' $(GOVERNANCE_BASE_ARGS)
	$(GOVERNANCE)/docs-context.mjs --check
	$(GOVERNANCE)/ratchet-baseline.mjs $(GOVERNANCE_BASE_ARGS)
	$(GOVERNANCE)/sync-governance.mjs --check \
		--source .claude/skills/sustainable-engineering/scripts \
		--source .claude/skills/doc-stewardship/scripts \
		--source .claude/skills/unslop/scripts \
		--source .claude/skills/adversarial-review/scripts
	$(GOVERNANCE)/sync-governance.mjs --check \
		--source .agents/skills/sustainable-engineering/scripts \
		--source .agents/skills/doc-stewardship/scripts \
		--source .agents/skills/unslop/scripts \
		--source .agents/skills/adversarial-review/scripts
	$(GOVERNANCE)/verify-diff-hygiene.mjs --files $$(find cmd internal web/src web/eslint page scripts/governance -type f \( -name '*.go' -o -name '*.ts' -o -name '*.tsx' -o -name '*.js' -o -name '*.mjs' \) | sort)

fmt:
	$(GOLANGCI_LINT) fmt ./...

# Go 的生成代码在 gen/。
generate:
	go tool -modfile=tools/go.mod buf lint
	go tool -modfile=tools/go.mod buf generate

# 与 release.yml 相同：一个二进制一个文件 dist/release/<程序名>-<os>-<arch>，加 SHA256SUMS。
dist: web
	@rm -rf dist/release && mkdir -p dist/release
	@for t in $(TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		echo "构建 $$t"; \
		for b in $(BINS); do \
			CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' -o dist/release/$$b-$$os-$$arch$$ext ./cmd/$$b || exit 1; \
		done; \
	done
	@cd dist/release && shasum -a 256 * > SHA256SUMS && cat SHA256SUMS

clean:
	rm -rf dist internal/server/web/ui/dist
