package db

import "time"

var OpenAndPing, ConnectFailure = openAndPing, connectFailure

func SetConnectAttemptTimeout(timeout time.Duration) (restore func()) {
	previous := connectAttemptTimeout
	connectAttemptTimeout = timeout
	return func() { connectAttemptTimeout = previous }
}
