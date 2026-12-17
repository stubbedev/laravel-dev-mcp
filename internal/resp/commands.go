package resp

// The Redis commands the project sends.
const (
	CommandAsking        = "ASKING"
	CommandAuth          = "AUTH"
	CommandCluster       = "CLUSTER"
	CommandConfig        = "CONFIG"
	CommandDBSize        = "DBSIZE"
	CommandExec          = "EXEC"
	CommandGet           = "GET"
	CommandInfo          = "INFO"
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

// InfoServer is the section of CommandInfo that describes the server
// process, and InfoRunID the field of it that names one run of the server.
const (
	InfoServer = "server"
	InfoRunID  = "run_id"
)

// ClusterSlots is the subcommand of CommandCluster that maps each range of
// hash slots to the nodes that serve it.
const ClusterSlots = "SLOTS"

// The kinds of the error replies with which a cluster node sends a command
// to another node: RedirectMoved for a slot that node now owns, RedirectAsk
// for a key of a slot being migrated to it, to be sent after CommandAsking.
const (
	RedirectMoved = "MOVED"
	RedirectAsk   = "ASK"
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
