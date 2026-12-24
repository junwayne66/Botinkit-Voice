module vfs.local/memoryadapter

go 1.22

require (
	vfs.local/memory v0.0.0
	vfs.local/server v0.0.0
)

require (
	github.com/gorilla/websocket v1.5.3 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace vfs.local/server => ../..

replace vfs.local/memory => ../../../memory
