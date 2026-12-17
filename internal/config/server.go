// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// ServerConfig is the top-level runtime configuration loaded from sluice.yaml.
// All fields have sensible defaults so an empty YAML file still yields a
// usable (if minimal) server configuration.
type ServerConfig struct {
	REST        RESTConfig        `mapstructure:"rest"`
	MCP         MCPConfig         `mapstructure:"mcp"`
	Admin       AdminConfig       `mapstructure:"admin"`
	DuckDB      DuckDBConfig      `mapstructure:"duckdb"`
	DataSources DataSourcesConfig `mapstructure:"datasources"`
	Policies    PoliciesConfig    `mapstructure:"policies"`
	Audit       AuditConfig       `mapstructure:"audit"`
	Logging     LoggingConfig     `mapstructure:"logging"`
	Tracing     TracingConfig     `mapstructure:"tracing"`
	Identity    IdentityConfig    `mapstructure:"identity"`
	Limits      LimitsConfig      `mapstructure:"limits"`
	Cache       CacheConfig       `mapstructure:"cache"`
	Approval    ApprovalConfig    `mapstructure:"approval"`
	Budget      BudgetConfig      `mapstructure:"budget"`
	Sample      SampleConfig      `mapstructure:"sample"`
	Synthetic   SyntheticConfig   `mapstructure:"synthetic"`
}

// RESTConfig configures the public REST transport. TLS is MVP-optional.
type RESTConfig struct {
	Listen         string        `mapstructure:"listen"`
	TLS            *TLSConfig    `mapstructure:"tls"`
	MaxBodyBytes   int64         `mapstructure:"maxBodyBytes"`
	RequestTimeout time.Duration `mapstructure:"requestTimeout"`
	// ReadyDetails adds the name and the last error of each unhealthy
	// data source to GET /v1/ready. That route needs no login, so only
	// turn it on where nobody but a trusted caller reaches the REST port.
	ReadyDetails bool `mapstructure:"readyDetails"`
}

// MCPConfig configures the Model Context Protocol transport.
type MCPConfig struct {
	Enabled        bool          `mapstructure:"enabled"`
	Transport      string        `mapstructure:"transport"` // "stdio" | "streamable_http"
	Listen         string        `mapstructure:"listen"`
	TLS            *TLSConfig    `mapstructure:"tls"`
	SessionIdleMax time.Duration `mapstructure:"sessionIdleMax"`

	// TokenRef is a secret:// reference to a static JWT bearer token that
	// pins the identity of the serve-embedded stdio transport. Resolved
	// once at boot through the same identity pipeline as the HTTP
	// transports.
	TokenRef string `mapstructure:"tokenRef"`
	// APIKeyRef is a secret:// reference to a static API key
	// ("<id>.<secret>") used the same way. When both are set, the JWT is
	// tried first.
	APIKeyRef string `mapstructure:"apiKeyRef"`
	// AllowAnonymous lets the MCP transport run without a credential:
	// stdio pins the anonymous subject; streamable_http admits
	// credential-less requests as anonymous instead of rejecting with 401.
	AllowAnonymous bool `mapstructure:"allowAnonymous"`
}

// AdminConfig configures the admin transport (metrics, reload, health).
type AdminConfig struct {
	Enabled bool       `mapstructure:"enabled"`
	Listen  string     `mapstructure:"listen"`
	Token   string     `mapstructure:"token"`
	TLS     *TLSConfig `mapstructure:"tls"`
	// AllowAnonymous lets the admin API run without a token on a
	// listener that is not loopback only. Without it such a start fails.
	AllowAnonymous bool `mapstructure:"allowAnonymous"`
}

// DuckDBConfig configures the embedded DuckDB engine. MaxOpen/MaxIdle are
// Go sql.DB pool settings; MemoryLimit/Threads/TempDir are DuckDB PRAGMAs.
type DuckDBConfig struct {
	MemoryLimit string `mapstructure:"memoryLimit"`
	Threads     int    `mapstructure:"threads"`
	TempDir     string `mapstructure:"tempDir"`
	// ExtensionDirectory is DuckDB's extension_directory. The container
	// images set it, so the extensions load for any user id.
	ExtensionDirectory string        `mapstructure:"extensionDirectory"`
	MaxOpen            int           `mapstructure:"maxOpen"`
	MaxIdle            int           `mapstructure:"maxIdle"`
	ConnMaxIdle        time.Duration `mapstructure:"connMaxIdle"`
}

// DataSourcesConfig controls how data sources are attached. Directory is
// not read: DataSource manifests load from policies.directory, and Validate
// refuses the key.
type DataSourcesConfig struct {
	Directory string `mapstructure:"directory"`
	FailFast  bool   `mapstructure:"failFast"`
	Reload    bool   `mapstructure:"reload"`
}

// PoliciesConfig locates the directory of policy YAML manifests.
type PoliciesConfig struct {
	Directory string `mapstructure:"directory"`
	Reload    bool   `mapstructure:"reload"`
	// Engine selects the policy-decision engine: "yaml" (default), "opa",
	// or "composite". Composite fans out across Composite.Members.
	Engine    string          `mapstructure:"engine"`
	Composite CompositeConfig `mapstructure:"composite"`
	OPA       OPAConfig       `mapstructure:"opa"`
	Rebac     RebacConfig     `mapstructure:"rebac"`
}

// CompositeConfig lists the ordered engine members for engine=composite.
type CompositeConfig struct {
	Members []string `mapstructure:"members"`
}

// OPAConfig configures the embedded OPA engine.
type OPAConfig struct {
	ModuleDir string `mapstructure:"moduleDir"`
	Query     string `mapstructure:"query"`
}

// RebacConfig configures the ReBAC engine's check cache.
type RebacConfig struct {
	CacheTTL  time.Duration `mapstructure:"cacheTtl"`
	CacheSize int           `mapstructure:"cacheSize"`
}

// AuditConfig selects audit sinks. The file sink is the durable,
// hash-chained record; syslog and s3 are best-effort secondary sinks that
// receive every record but never gate a query.
type AuditConfig struct {
	File   *FileSinkConfig   `mapstructure:"file"`
	Syslog *SyslogSinkConfig `mapstructure:"syslog"` // nil = disabled
	S3     *S3SinkConfig     `mapstructure:"s3"`     // nil = disabled

	// FailClosed refuses to serve a query when its access audit record
	// cannot be queued: the queue stays full, or the file sink cannot
	// write. It does not wait for the file write or the fsync. Default
	// true. Set to false to serve on an audit drop.
	FailClosed bool `mapstructure:"failClosed"`

	// SQLSampleBytes caps the leading bytes of request SQL copied into
	// each audit record's sql_sample. 0 disables sampling entirely.
	SQLSampleBytes int `mapstructure:"sqlSampleBytes"`

	// ChainKeyRef is a secret:// reference to the key of the hash chain,
	// at least 32 bytes. With it every new record has a keyed hash. Empty
	// keeps the plain chain.
	ChainKeyRef string `mapstructure:"chainKeyRef"`
}

// FileSinkConfig configures the append-only audit log file.
type FileSinkConfig struct {
	Path         string `mapstructure:"path"`
	RotateDaily  bool   `mapstructure:"rotateDaily"`
	RotateSizeMB int    `mapstructure:"rotateSizeMB"`
	Genesis      string `mapstructure:"genesis"` // secret:// ref
}

// SyslogSinkConfig forwards each audit record to a syslog daemon
// (RFC 5424; octet-counted on stream transports). Fire-and-forget: the
// file sink remains the durable record.
type SyslogSinkConfig struct {
	Network  string `mapstructure:"network"`  // udp (default) | tcp | unix | unixgram
	Address  string `mapstructure:"address"`  // host:port or socket path; required
	Facility string `mapstructure:"facility"` // local0..local7, daemon, auth, ...; default local0
	Tag      string `mapstructure:"tag"`      // RFC 5424 APP-NAME; default "sluice"
}

// S3SinkConfig batches audit records into newline-delimited JSON objects
// in an S3(-compatible) bucket, optionally under Object Lock retention.
type S3SinkConfig struct {
	Endpoint       string        `mapstructure:"endpoint"` // default s3.amazonaws.com
	Bucket         string        `mapstructure:"bucket"`   // required
	Prefix         string        `mapstructure:"prefix"`   // default "audit/"
	Region         string        `mapstructure:"region"`
	Insecure       bool          `mapstructure:"insecure"`       // plain HTTP (dev / MinIO)
	ForcePathStyle bool          `mapstructure:"forcePathStyle"` // path-style addressing (MinIO)
	ObjectLock     string        `mapstructure:"objectLock"`     // "" | governance | compliance
	RetentionDays  int           `mapstructure:"retentionDays"`  // required when objectLock is set
	CredentialsRef string        `mapstructure:"credentialsRef"` // secret:// JSON; empty = env/IAM chain
	UploadInterval time.Duration `mapstructure:"uploadInterval"` // default 30s
	UploadBytes    int           `mapstructure:"uploadBytes"`    // default 1 MiB
	MaxBufferBytes int           `mapstructure:"maxBufferBytes"` // default 8 MiB
}

// LoggingConfig controls slog output.
type LoggingConfig struct {
	Level  string `mapstructure:"level"`  // debug/info/warn/error
	Format string `mapstructure:"format"` // json/text
	// MaxErrorBytes cuts the text of a logged error after this many bytes.
	// DuckDB quotes values of the statement in its messages, so without a
	// cut a caller decides how long a log line gets. 0 turns the cut off.
	MaxErrorBytes int `mapstructure:"maxErrorBytes"`
}

// TracingConfig controls OpenTelemetry span export. Disabled by default;
// when enabled, an OTLP endpoint is required.
type TracingConfig struct {
	Enabled     bool    `mapstructure:"enabled"`
	Endpoint    string  `mapstructure:"endpoint"`    // OTLP host:port
	Protocol    string  `mapstructure:"protocol"`    // grpc (default) / http
	Insecure    bool    `mapstructure:"insecure"`    // plaintext export (dev)
	SampleRatio float64 `mapstructure:"sampleRatio"` // 0..1, parent-based; default 1.0
}

// IdentityConfig holds process-wide identity settings. SubjectBinding
// manifests live alongside policies.
type IdentityConfig struct {
	APIKeyPepper string `mapstructure:"apiKeyPepper"` // secret:// ref
}

// LimitsConfig bundles request-size / concurrency / rate / cross-catalog
// switches. The rate fields are token buckets: RPS refills, Burst caps.
// GlobalRPS bounds all /v1/query traffic before identity resolution;
// PerIPRPS adds a per-remote-IP bucket on the same path (off by default —
// behind a load balancer every request shares the LB's address);
// DefaultSubjectRPS applies to authenticated subjects whose binding has no
// explicit rateLimit. Zero RPS disables the respective bucket.
type LimitsConfig struct {
	MaxRows             int64         `mapstructure:"maxRows"`
	MaxRowsCeiling      int64         `mapstructure:"maxRowsCeiling"`
	MaxResultBytes      int64         `mapstructure:"maxResultBytes"`
	MaxSQLBytes         int           `mapstructure:"maxSqlBytes"`
	QueryTimeout        time.Duration `mapstructure:"queryTimeout"`
	MaxQueryTimeout     time.Duration `mapstructure:"maxQueryTimeout"`
	MaxConcurrent       int           `mapstructure:"maxConcurrent"`
	DisableCrossCatalog bool          `mapstructure:"disableCrossCatalog"`
	GlobalRPS           float64       `mapstructure:"globalRps"`
	GlobalBurst         int           `mapstructure:"globalBurst"`
	PerIPRPS            float64       `mapstructure:"perIpRps"`
	PerIPBurst          int           `mapstructure:"perIpBurst"`
	PerIPMaxBuckets     int           `mapstructure:"perIpMaxBuckets"`
	DefaultSubjectRPS   float64       `mapstructure:"defaultSubjectRps"`
	DefaultSubjectBurst int           `mapstructure:"defaultSubjectBurst"`
}

// CacheConfig configures the optional rewrite/decision cache.
type CacheConfig struct {
	Rewrite RewriteCacheConfig `mapstructure:"rewrite"`
}

// BudgetConfig configures per-subject daily budget enforcement.
type BudgetConfig struct {
	Enabled       bool          `mapstructure:"enabled"`
	StateDir      string        `mapstructure:"stateDir"`
	FlushInterval time.Duration `mapstructure:"flushInterval"`
	FailClosed    bool          `mapstructure:"failClosed"`
	RetentionDays int           `mapstructure:"retentionDays"`
}

// SampleConfig bounds the sample endpoint.
type SampleConfig struct {
	MaxRows      int64 `mapstructure:"maxRows"`
	MinGroupRows int64 `mapstructure:"minGroupRows"`
}

// SyntheticConfig configures synthetic data sources.
type SyntheticConfig struct {
	// Dir holds the snapshots and reports, one folder per data source.
	Dir string `mapstructure:"dir"`
	// MaxRatio caps the synthetic rows of a table as a share of its
	// source rows.
	MaxRatio float64 `mapstructure:"maxRatio"`
	// BuildTimeout cancels a server build that runs longer.
	BuildTimeout time.Duration `mapstructure:"buildTimeout"`
}

// ApprovalConfig configures the human-approval workflow. The feature
// activates when at least one ApprovalPolicy is loaded; PublicBaseURL is
// then required (validated at serve boot).
type ApprovalConfig struct {
	PublicBaseURL  string            `mapstructure:"publicBaseUrl"`
	Webhooks       []ApprovalWebhook `mapstructure:"webhooks"`
	SyncWait       time.Duration     `mapstructure:"syncWait"`       // in-request wait before ERR_APPROVAL_PENDING
	RequestTTL     time.Duration     `mapstructure:"requestTtl"`     // pending-request lifetime
	GrantTTL       time.Duration     `mapstructure:"grantTtl"`       // approved-grant lifetime
	MaxPending     int               `mapstructure:"maxPending"`     // cap on concurrent pending requests
	SQLSampleBytes int               `mapstructure:"sqlSampleBytes"` // webhook SQL payload cap

	// MaxPendingPerSubject caps the pending requests of one subject, so
	// one subject cannot fill the queue.
	MaxPendingPerSubject int `mapstructure:"maxPendingPerSubject"`

	// Persist stores pending requests and unconsumed grants in SQLite
	// under StateDir so approvals survive a restart. Default false
	// (in-memory, dev posture). A store that cannot open fails startup —
	// silently degrading to memory-only would be worse.
	Persist  bool   `mapstructure:"persist"`
	StateDir string `mapstructure:"stateDir"` // default "./state" (shared with budget)
}

// ApprovalWebhook is one outbound approval target. HeadersRef is a
// secret:// reference to a JSON object of header name → value (e.g. an
// Authorization bearer), resolved at boot/reload.
type ApprovalWebhook struct {
	URL        string        `mapstructure:"url"`
	HeadersRef string        `mapstructure:"headersRef"`
	Timeout    time.Duration `mapstructure:"timeout"`
}

// RewriteCacheConfig controls the (Decision, RewriteResult) cache. It is
// disabled by default — a conservative posture for a security proxy, where
// memoising a decision must never outlive the snapshot it was made under.
type RewriteCacheConfig struct {
	Enabled bool          `mapstructure:"enabled"`
	Size    int           `mapstructure:"size"`
	TTL     time.Duration `mapstructure:"ttl"`
}

// TLSConfig holds server TLS material. A non-empty ClientCA enables
// mutual TLS (clients must present a certificate signed by that CA).
// ClientAuth optionally spells the only supported mode,
// "require_and_verify", explicitly; a set ClientCA already implies it.
type TLSConfig struct {
	CertFile   string `mapstructure:"certFile"`
	KeyFile    string `mapstructure:"keyFile"`
	ClientCA   string `mapstructure:"clientCA"`
	ClientAuth string `mapstructure:"clientAuth"`
}

// DefaultServerConfig returns the ServerConfig populated with MVP defaults.
// Callers use this as the starting point before merging YAML/env/flags.
func DefaultServerConfig() ServerConfig {
	return ServerConfig{
		REST: RESTConfig{
			Listen:         ":8080",
			MaxBodyBytes:   1 << 20,
			RequestTimeout: 30 * time.Second,
		},
		MCP: MCPConfig{
			Enabled:        false,
			Transport:      "stdio",
			SessionIdleMax: 30 * time.Minute,
		},
		Admin: AdminConfig{
			Enabled: false,
			Listen:  ":9091",
		},
		DuckDB: DuckDBConfig{
			MemoryLimit: "4GB",
			Threads:     0,
			MaxOpen:     4,
			MaxIdle:     2,
			ConnMaxIdle: 5 * time.Minute,
		},
		DataSources: DataSourcesConfig{
			FailFast: true,
		},
		Policies: PoliciesConfig{
			Directory: "./policies.d",
			Reload:    true,
			Engine:    "yaml",
			Composite: CompositeConfig{Members: []string{"yaml"}},
			OPA:       OPAConfig{Query: "data.sluice.main"},
			Rebac:     RebacConfig{CacheTTL: 10 * time.Second, CacheSize: 10000},
		},
		Logging: LoggingConfig{
			Level:         "info",
			Format:        "json",
			MaxErrorBytes: 4096,
		},
		Tracing: TracingConfig{
			Protocol:    "grpc",
			SampleRatio: 1.0,
		},
		Audit: AuditConfig{
			FailClosed:     true,
			SQLSampleBytes: 2048,
		},
		Limits: LimitsConfig{
			MaxRows:         100_000,
			MaxRowsCeiling:  100_000,
			MaxResultBytes:  64 << 20,
			MaxSQLBytes:     1 << 20,
			QueryTimeout:    30 * time.Second,
			MaxQueryTimeout: 30 * time.Second,
			MaxConcurrent:   100,
			GlobalRPS:       500,
			GlobalBurst:     1000,
			PerIPMaxBuckets: 10_000,
		},
		Cache: CacheConfig{
			Rewrite: RewriteCacheConfig{
				Enabled: false,
				Size:    4096,
				TTL:     60 * time.Second,
			},
		},
		Approval: ApprovalConfig{
			SyncWait:       20 * time.Second,
			RequestTTL:     15 * time.Minute,
			GrantTTL:       5 * time.Minute,
			MaxPending:     1000,
			SQLSampleBytes: 2048,
			Persist:        false,
			StateDir:       "./state",

			MaxPendingPerSubject: 10,
		},
		Budget: BudgetConfig{
			Enabled:       false,
			StateDir:      "./state",
			FlushInterval: 5 * time.Second,
			FailClosed:    true,
			RetentionDays: 35,
		},
		Sample: SampleConfig{
			MaxRows:      10_000,
			MinGroupRows: 10,
		},
		Synthetic: SyntheticConfig{
			Dir:          "./synthetic",
			MaxRatio:     0.2,
			BuildTimeout: time.Hour,
		},
	}
}

// LoadServer reads the YAML file at path, applies environment-variable
// overrides (SLUICE_REST__LISTEN → rest.listen), and optional pflag overrides,
// then returns a fully-populated ServerConfig.
//
// An empty path reads no file: LoadServer returns DefaultServerConfig +
// env/flag overlays so `sluice` works with zero config on first run. A
// path that is set must name a readable file: a typo in it would
// otherwise start the gateway with the defaults.
func LoadServer(path string, flagSet *pflag.FlagSet) (*ServerConfig, error) {
	v := viper.New()

	v.SetEnvPrefix("SLUICE")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "__"))
	bindEnv(v, reflect.TypeFor[ServerConfig](), "")

	if path != "" {
		v.SetConfigFile(path)
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("config: read %s: %w", path, err)
		}
	}

	if flagSet != nil {
		if err := v.BindPFlags(flagSet); err != nil {
			return nil, fmt.Errorf("config: bind flags: %w", err)
		}
	}

	// The defaults are the base. Unmarshal sets what the file, the
	// environment and the flags hold.
	cfg := DefaultServerConfig()
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("config: unmarshal: %w", err)
	}
	return &cfg, nil
}

// CheckServerKeys reports the keys of the file at path that the server
// config does not have. LoadServer ignores such a key, so a typo keeps the
// default without a word. A file that cannot be read is no error here:
// LoadServer has already reported that.
func CheckServerKeys(path string) error {
	v := viper.New()
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		return nil
	}
	var cfg ServerConfig
	if err := v.UnmarshalExact(&cfg); err != nil {
		// The decoder names the Go type for a key at the top level.
		msg := strings.TrimPrefix(err.Error(), "decoding failed due to the following error(s):\n\n")
		msg = strings.ReplaceAll(msg, "'config.ServerConfig'", "the top level")
		return fmt.Errorf("server config has unknown keys:\n%s", msg)
	}
	return nil
}

// bindEnv makes every scalar key of the config known to viper, so that
// its SLUICE_* variable is read. A key that viper does not know is not
// looked up in the environment, also not with AutomaticEnv. Only leaves
// are bound, never a block: a variable that is not set then leaves an
// optional block nil, and a nil block is not validated. A list of blocks,
// such as approval.webhooks, has no variable.
func bindEnv(v *viper.Viper, t reflect.Type, prefix string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		key := f.Tag.Get("mapstructure")
		if key == "" {
			continue
		}
		if prefix != "" {
			key = prefix + "." + key
		}
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch {
		case ft.Kind() == reflect.Struct:
			bindEnv(v, ft, key)
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
		default:
			_ = v.BindEnv(key)
		}
	}
}
