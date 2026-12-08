package migrate

var LockKey, ParseCommand = lockKey, parseCommand

func (s Set) Head() int64 { return s.head() }
