package resp

// The Redis commands the project sends.
const (
	CommandAuth          = "AUTH"
	CommandConfig        = "CONFIG"
	CommandDBSize        = "DBSIZE"
	CommandExec          = "EXEC"
	CommandGet           = "GET"
	CommandLLen          = "LLEN"
	CommandLRange        = "LRANGE"
	CommandMulti         = "MULTI"
	CommandPing          = "PING"
	CommandPSubscribe    = "PSUBSCRIBE"
	CommandScan          = "SCAN"
	CommandSelect        = "SELECT"
	CommandSet           = "SET"
	CommandTTL           = "TTL"
	CommandZCard         = "ZCARD"
	CommandZCount        = "ZCOUNT"
	CommandZRangeByScore = "ZRANGEBYSCORE"
)

// The subcommands of CommandConfig.
const (
	ConfigGet = "GET"
	ConfigSet = "SET"
)

// The option words of the commands the project sends: ArgMatch and ArgCount
// of CommandScan, ArgLimit and ArgWithScores of CommandZRangeByScore.
const (
	ArgCount      = "COUNT"
	ArgLimit      = "LIMIT"
	ArgMatch      = "MATCH"
	ArgWithScores = "WITHSCORES"
)

// NotifyKeyspaceEvents is the server setting that selects the keyspace
// notifications the server publishes.
const NotifyKeyspaceEvents = "notify-keyspace-events"
