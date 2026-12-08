# 一次性 Runner 的镜像（托管执行，docs/DEPLOY.md #5.7）：kiln-runner，加上它在宿主一侧用到的 docker CLI 和 git。
# 在仓库根目录执行：docker build -f deploy/runner.Dockerfile -t kiln-runner .

FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
# 构建阶段使用目标平台镜像；禁止通过设置 GOOS / GOARCH 交叉编译。
RUN test "$(go env GOHOSTOS)/$(go env GOHOSTARCH)" = "${TARGETOS}/${TARGETARCH}"
# 静态链接：同一个文件还要挂进 job 容器，作为 step 中 git 的凭据助手。
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/hewenyu/kilnflow.dev/internal/buildinfo.version=${VERSION}" -o /kiln-runner ./cmd/kiln-runner

FROM docker:29-cli
RUN apk add --no-cache git
COPY --from=build /kiln-runner /usr/local/bin/kiln-runner
ENTRYPOINT ["kiln-runner"]
