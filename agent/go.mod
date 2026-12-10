module github.com/zenit-hosting-de/zenitdeck/agent

go 1.26.0

require (
	connectrpc.com/connect v1.21.1
	github.com/coreos/go-systemd/v22 v22.8.0
	github.com/google/go-cmp v0.7.0
	github.com/zenit-hosting-de/zenitdeck/proto v0.0.0
	golang.org/x/sys v0.51.0
	google.golang.org/grpc v1.85.0
	google.golang.org/protobuf v1.36.12
)

require (
	github.com/creack/pty v1.1.24
	github.com/godbus/dbus/v5 v5.1.0 // indirect
	golang.org/x/crypto v0.60.0
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260817212433-ac3dfec99bb1 // indirect
)

replace github.com/zenit-hosting-de/zenitdeck/proto => ../proto
