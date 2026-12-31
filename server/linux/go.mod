module pulse-v8-daemon

go 1.24.0

require (
	github.com/gorilla/websocket v1.5.3
	github.com/jezek/xgb v1.3.1
	github.com/quic-go/quic-go v0.59.0
	github.com/quic-go/webtransport-go v0.10.0
	golang.org/x/sys v0.41.0
	pulse-linux-gpu v0.0.0
)

replace pulse-linux-gpu => ../linux-gpu

require (
	github.com/dunglas/httpsfv v1.1.0 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	golang.org/x/crypto v0.41.0 // indirect
	golang.org/x/net v0.43.0 // indirect
	golang.org/x/text v0.28.0 // indirect
)
