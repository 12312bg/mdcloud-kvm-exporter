> ⚠️ 本仓库已合并进 [`12312bg/mdcloud`](https://github.com/12312bg/mdcloud) 的 `mdcloud-kvm-exporter/` 目录（不保留 git 历史，直接拷贝当前文件），后续变更请到主仓库提交。本仓库仅作历史存档保留。

## 构建
CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -o mdcloud-kvm-exporter main.go
