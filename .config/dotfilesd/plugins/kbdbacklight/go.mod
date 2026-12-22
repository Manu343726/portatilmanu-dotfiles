module plugins/kbdbacklight

go 1.26.3

replace dotfilesd => /home/manu343726/dotfilesd

require (
	connectrpc.com/connect v1.20.0
	dotfilesd v0.0.0
	google.golang.org/protobuf v1.36.11
)

require (
	connectrpc.com/grpcreflect v1.3.0 // indirect
	github.com/creack/pty v1.1.24 // indirect
	golang.org/x/net v0.54.0 // indirect
	golang.org/x/sys v0.46.0 // indirect
	golang.org/x/term v0.44.0 // indirect
	golang.org/x/text v0.38.0 // indirect
	gopkg.in/natefinch/lumberjack.v2 v2.2.1 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

// Plugin-to-plugin: kbdbacklight consumes idle.IdleService over Connect RPC.
require plugins/idle v0.0.0

replace plugins/idle => /home/manu343726/.config/dotfilesd/plugins/idle
