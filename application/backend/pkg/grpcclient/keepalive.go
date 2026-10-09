package grpcclient

import (
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
)

// A call that hears nothing for 15 s pings; 10 s unanswered drops the connection. Idle ones never ping: servers refuse.
var Keepalive = grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 15 * time.Second, Timeout: 10 * time.Second})
