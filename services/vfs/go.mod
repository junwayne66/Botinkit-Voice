module vfs.local/server

go 1.22

require (
	github.com/gorilla/websocket v1.5.3
	gopkg.in/yaml.v3 v3.0.1
	vfs.local/memory v0.0.0
)

replace vfs.local/memory => ../memory
