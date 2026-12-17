package app

// cacheDriver is a cache store's driver as config/cache.php names it.
// Database drivers are dbconn.Driver values, queue drivers queue.Driver
// values.
type cacheDriver string

// The cache drivers the state tool inspects.
const (
	cacheRedis    cacheDriver = "redis"
	cacheDatabase cacheDriver = "database"
	cacheFile     cacheDriver = "file"
)

// logDriver is a log channel's driver as config/logging.php names it.
type logDriver string

// The log drivers whose files the log tools read.
const (
	logStack  logDriver = "stack"
	logSingle logDriver = "single"
	logDaily  logDriver = "daily"
)

// Directories of a Laravel app that the tools read, relative to its root.
const (
	storageDir = "storage"
	logsDir    = storageDir + "/logs"
)

// Output formats a tool call may ask for with `format`.
const (
	formatJSON = "json"
	formatTOON = "toon"
)

// The app URL variable, and the URL Laravel's stock config/app.php gives the
// app when it is unset.
const (
	appURLEnv     = "APP_URL"
	defaultAppURL = "http://localhost"
)

// MCP content block type for plain text.
const contentText = "text"

// doctor check outcomes.
const (
	statusOK    = "ok"
	statusWarn  = "warn"
	statusError = "error"
	statusSkip  = "skip"
)

// Profiling and log sources.
const (
	sourceClockwork = "clockwork"
	sourceDebugbar  = "debugbar"
	sourceTelescope = "telescope"
	sourceApp       = "app"
	sourceError     = "error"
	sourceBrowser   = "browser"
	sourceDev       = "dev"
)

// Keys shared by tool results and the config maps they are built from.
const (
	keyNote       = "note"
	keyDriver     = "driver"
	keyDatabase   = "database"
	keyPassword   = "password"
	keyPath       = "path"
	keyConnection = "connection"
	keyQueue      = "queue"
	keyTable      = "table"
)
