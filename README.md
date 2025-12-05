##构建  
CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -o mdcloud-kvm-exporter main.go
