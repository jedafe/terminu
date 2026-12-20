// Ref: .teos/conventions/env-vars-catalog.md, .teos/sections/01-foundation-tech-stack.md
// TU_* env vars; optional terminu.toml overrides; precedence env > file > default.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jedafe/terminu/internal/hostctx"
)

type Config struct {
	Port                        int
	Bind                        string
	PublicURL                   string
	DataDir                     string
	SQLitePath                  string
	SessionSecret               string
	AdminUser                   string
	AdminPassHash               string
	AdminPassword               string
	AllowedOrigins              []string
	DefaultShell                string
	SessionBufferKB             int
	MaxSessions                 int
	ReconnectWindowSec          int
	QuiescenceMS                int
	ScanBottomRows              int
	PromptActions               string // off | on — ADR-014 operator opt-in; anything unrecognized is off
	InsertText                  string // off | on — ADR-015 insert-no-enter opt-in; anything unrecognized is off
	InsertAgentComposer         string // off | on — separate composer-class opt-in; anything unrecognized is off
	InsertMaxInFlight           int
	AlertRearmSec               int
	ScreenScrollback            int
	LLMEnabled                  bool
	LLMProvider                 string
	LLMEndpoint                 string
	LLMAPIKey                   string
	LLMModel                    string
	AgentsEnabled               bool
	AgentsCatalog               string
	PromptBuilderEnabled        bool
	PromptBuilderMCPConfigMaxKB int
	ProjectsEnabled             bool
	ProjectScanMaxFiles         int
	ProjectScanMaxFileKB        int
	ProjectScanMaxTotalKB       int
	ProjectCorpusFileMaxKB      int
	DockerSocket                string
	SFTPEnabled                 bool
	SFTPPort                    int
	FilesEnabled                bool
	FileLocalRoots              string // comma-separated alias=/absolute/path — the local confinement model
	FileS3Endpoint              string
	FileS3Region                string
	FileS3AccessKey             string
	FileS3SecretKey             string
	FileS3PathStyle             bool
	FileTransferChunkKB         int
	FileTransferMaxInFlight     int
	FilePreviewMaxKB            int
	FileWriteMaxKB              int
	LocalTargetMode             string // host | nsenter | container
	HostUser                    string // user spawned sessions switch to (host/nsenter modes)
	HostHome                    string // optional explicit home for that user (needed for nonstandard nsenter homes)
	SSHKnownHosts               string
	SSHConnectTimeoutSec        int
	SSHKeepaliveSec             int
	SSHPSIntervalSec            int
	SSHInsertProbeTimeoutMS     int
	TargetPinProbeMaxInFlight   int
	PinProbeOutputMaxKB         int
	AuditProbeRetentionDays     int
	FileTransferRetentionDays   int
	FileTransferStagedMaxMB     int
	LogLevel                    string
	SecretsKey                  string
	SecretsKeyRotateFrom        string
	WSMaxFrameKB                int
	WSCompression               string // off | message | context — permessage-deflate mode
	// Rate tiers (§10) — per-IP fixed-window limits. The terminal data
	// plane (ws input/output) is never rate-limited below usability.
	RateReadPerMin   int
	TrustedProxy     string
	RateMutatePerMin int

	// Node machine-channel knobs central reads (env-vars-catalog machine
	// tier). Numeric values are strictly validated at load: zero/negative/
	// malformed fail config load rather than silently clamping.
	NodeEnrollTTLSec          int
	NodeEnrollMaxTTLSec       int
	NodeEnrollBundleMaxKB     int
	NodeEnrollExchangeMaxKB   int
	NodeEnrollAttemptsPerMin  int
	NodeMachineHalfOpenPerMin int
	NodeMachineHalfOpenMax    int
	NodeChannelReplacePerMin  int
	NodeControlKeepaliveSec   int
	NodeHandshakeTimeoutSec   int
	NodeUnknownGraceSec       int
	NodeControlMaxFrameKB     int
	NodeInventoryMaxKB        int
	NodeOutputCreditKB        int
	NodeStreamChunkKB         int
	NodeSnapshotMaxKB         int
	NodeInputWindowFrames     int
	NodeProbeMaxInFlight      int
	NodeClassifyTimeoutMS     int
	NodeDistDir               string
	NodeDistBaseURL           string
	NodeDistMaxArtifacts      int
	NodeBootstrapTimeoutSec   int
	NodeSSHOpTimeoutSec       int
	NodeBootstrapEnrollTTLSec int
	NodeChannelWaitSec        int
	NodeDrainTimeoutSec       int
}

// SessionHostUser is the effective account session-side filesystem and
// probe resolution must use. HostUser only applies to host/nsenter
// placement; in container mode sessions run as the daemon account even
// if a stale host.user key exists.
func (c *Config) SessionHostUser() string {
	if c.LocalTargetMode == "host" || c.LocalTargetMode == "nsenter" {
		return c.HostUser
	}
	return ""
}

// HostPlacement is the effective session-user filesystem placement. The
// explicit home only applies when a host user applies; container mode stays
// daemon-home even if a stale key exists.
func (c *Config) HostPlacement() hostctx.Placement {
	user := c.SessionHostUser()
	home := c.HostHome
	if user == "" {
		home = "" // host.home modifies TU_HOST_USER placement, never container/daemon-home placement
	}
	return hostctx.Placement{
		User:    user,
		HomeDir: home,
		Nsenter: c.LocalTargetMode == "nsenter",
	}
}

// PromptActionsOn is the single interpretation of the operator opt-in:
// exactly "on" enables actuation; every other value — including the empty
// string — is off (ADR-014: default-off, unrecognized is off).
func (c *Config) PromptActionsOn() bool { return c.PromptActions == "on" }

// InsertTextOn is the single interpretation of the insert-no-enter
// opt-in: exactly "on" enables the feature; every other value is off
// (ADR-015: default-off, server-authoritative, independent of the
// prompt-actions gate).
func (c *Config) InsertTextOn() bool { return c.InsertText == "on" }

// InsertAgentComposerOn is the single interpretation of the separate
// composer-class opt-in. It is deliberately independent: the global insert
// gate does not imply consent to the immediate-key-adjacent composer class.
func (c *Config) InsertAgentComposerOn() bool { return c.InsertAgentComposer == "on" }

func getenv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func getint(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// strictPositiveInt implements the machine-tier numeric discipline:
// zero, negative, or malformed values fail config load rather than
// clamping into a silent lie about machine-protocol bounds.
func strictPositiveInt(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s=%q — machine-tier numeric knobs must be positive integers", key, v)
	}
	return n, nil
}

func getbool(key string, def bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
	}
	return def
}

// Load reads terminu.toml (if present), then applies TU_* env over it.
// toml key = var minus TU_, lowercased, first '_' → '.' (env-vars-catalog).
func Load() (*Config, error) {
	c := &Config{
		Port:                        7700,
		Bind:                        "127.0.0.1",
		DataDir:                     "./data",
		SessionBufferKB:             512,
		MaxSessions:                 50,
		ReconnectWindowSec:          300,
		QuiescenceMS:                400,
		ScanBottomRows:              12,
		PromptActions:               "off",
		InsertText:                  "off",
		InsertAgentComposer:         "off",
		InsertMaxInFlight:           4,
		AlertRearmSec:               5,
		ScreenScrollback:            1000,
		DockerSocket:                "/var/run/docker.sock",
		SFTPPort:                    2022,
		FileS3Region:                "us-east-1",
		FileS3PathStyle:             true,
		FileTransferChunkKB:         1024,
		FileTransferMaxInFlight:     2,
		FilePreviewMaxKB:            512,
		FileWriteMaxKB:              1024,
		LocalTargetMode:             "container",
		LogLevel:                    "info",
		WSMaxFrameKB:                64,
		WSCompression:               "message",
		PromptBuilderMCPConfigMaxKB: 256,
		ProjectsEnabled:             false,
		ProjectScanMaxFiles:         2000,
		ProjectScanMaxFileKB:        256,
		ProjectScanMaxTotalKB:       8192,
		ProjectCorpusFileMaxKB:      256,
		SSHConnectTimeoutSec:        10,
		SSHKeepaliveSec:             30,
		SSHPSIntervalSec:            5,
		SSHInsertProbeTimeoutMS:     3000,
		TargetPinProbeMaxInFlight:   4,
		PinProbeOutputMaxKB:         64,
		AuditProbeRetentionDays:     90,
		FileTransferRetentionDays:   7,
		FileTransferStagedMaxMB:     4096,
		RateReadPerMin:              300,
		RateMutatePerMin:            120,
		NodeEnrollTTLSec:            900,
		NodeEnrollMaxTTLSec:         86400,
		NodeEnrollBundleMaxKB:       64,
		NodeEnrollExchangeMaxKB:     64,
		NodeEnrollAttemptsPerMin:    10,
		NodeMachineHalfOpenPerMin:   30,
		NodeMachineHalfOpenMax:      64,
		NodeChannelReplacePerMin:    5,
		NodeControlKeepaliveSec:     10,
		NodeHandshakeTimeoutSec:     10,
		NodeUnknownGraceSec:         120,
		NodeControlMaxFrameKB:       256,
		NodeInventoryMaxKB:          256,
		NodeOutputCreditKB:          256,
		NodeStreamChunkKB:           16,
		NodeSnapshotMaxKB:           2048,
		NodeInputWindowFrames:       64,
		NodeProbeMaxInFlight:        8,
		NodeClassifyTimeoutMS:       3000,
		NodeDistBaseURL:             "https://github.com/jedafe/terminu/releases/download",
		NodeDistMaxArtifacts:        10,
		NodeBootstrapTimeoutSec:     180,
		NodeSSHOpTimeoutSec:         300,
		NodeBootstrapEnrollTTLSec:   600,
		NodeChannelWaitSec:          90,
		NodeDrainTimeoutSec:         60,
	}
	applyToml(c)
	c.Port = getint("TU_PORT", c.Port)
	c.Bind = getenv("TU_BIND", c.Bind)
	c.PublicURL = getenv("TU_PUBLIC_URL", c.PublicURL)
	c.DataDir = getenv("TU_DATA_DIR", c.DataDir)
	c.SQLitePath = getenv("TU_SQLITE_PATH", filepath.Join(c.DataDir, "terminu.db"))
	c.SessionSecret = getenv("TU_SESSION_SECRET", c.SessionSecret)
	c.AdminUser = getenv("TU_ADMIN_USER", c.AdminUser)
	c.AdminPassHash = getenv("TU_ADMIN_PASS_HASH", c.AdminPassHash)
	c.AdminPassword = getenv("TU_ADMIN_PASSWORD", c.AdminPassword)
	if v := strings.TrimSpace(os.Getenv("TU_ALLOWED_ORIGINS")); v != "" {
		c.AllowedOrigins = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
	}
	c.DefaultShell = getenv("TU_DEFAULT_SHELL", c.DefaultShell)
	c.SessionBufferKB = getint("TU_SESSION_BUFFER_KB", c.SessionBufferKB)
	c.MaxSessions = getint("TU_MAX_SESSIONS", c.MaxSessions)
	c.ReconnectWindowSec = getint("TU_RECONNECT_WINDOW_S", c.ReconnectWindowSec)
	c.QuiescenceMS = getint("TU_QUIESCENCE_MS", c.QuiescenceMS)
	c.ScanBottomRows = getint("TU_SCAN_BOTTOM_ROWS", c.ScanBottomRows)
	c.PromptActions = getenv("TU_PROMPT_ACTIONS", c.PromptActions)
	c.InsertText = getenv("TU_INSERT_TEXT", c.InsertText)
	c.InsertAgentComposer = getenv("TU_INSERT_AGENT_COMPOSER", c.InsertAgentComposer)
	c.InsertMaxInFlight = getint("TU_INSERT_MAX_IN_FLIGHT", c.InsertMaxInFlight)
	c.AlertRearmSec = getint("TU_ALERT_REARM_S", c.AlertRearmSec)
	c.ScreenScrollback = getint("TU_SCREEN_SCROLLBACK_ROWS", c.ScreenScrollback)
	c.LLMEnabled = getbool("TU_LLM_ENABLED", c.LLMEnabled)
	c.LLMProvider = getenv("TU_LLM_PROVIDER", c.LLMProvider)
	c.LLMEndpoint = getenv("TU_LLM_ENDPOINT", c.LLMEndpoint)
	c.LLMAPIKey = getenv("TU_LLM_API_KEY", c.LLMAPIKey)
	c.LLMModel = getenv("TU_LLM_MODEL", c.LLMModel)
	c.AgentsEnabled = getbool("TU_AGENTS_ENABLED", c.AgentsEnabled)
	c.AgentsCatalog = getenv("TU_AGENTS_CATALOG", c.AgentsCatalog)
	c.PromptBuilderEnabled = getbool("TU_PROMPT_BUILDER_ENABLED", c.PromptBuilderEnabled)
	c.PromptBuilderMCPConfigMaxKB = getint("TU_PROMPT_BUILDER_MCP_CONFIG_MAX_KB", c.PromptBuilderMCPConfigMaxKB)
	c.ProjectsEnabled = getbool("TU_PROJECTS_ENABLED", c.ProjectsEnabled)
	c.ProjectScanMaxFiles = getint("TU_PROJECT_SCAN_MAX_FILES", c.ProjectScanMaxFiles)
	c.ProjectScanMaxFileKB = getint("TU_PROJECT_SCAN_MAX_FILE_KB", c.ProjectScanMaxFileKB)
	c.ProjectScanMaxTotalKB = getint("TU_PROJECT_SCAN_MAX_TOTAL_KB", c.ProjectScanMaxTotalKB)
	c.ProjectCorpusFileMaxKB = getint("TU_PROJECT_CORPUS_FILE_MAX_KB", c.ProjectCorpusFileMaxKB)
	c.DockerSocket = getenv("TU_DOCKER_SOCKET", c.DockerSocket)
	c.SFTPEnabled = getbool("TU_SFTP_ENABLED", c.SFTPEnabled)
	c.SFTPPort = getint("TU_SFTP_PORT", c.SFTPPort)
	c.FilesEnabled = getbool("TU_FILES_ENABLED", c.FilesEnabled)
	c.FileLocalRoots = getenv("TU_FILE_LOCAL_ROOTS", c.FileLocalRoots)
	c.FileS3Endpoint = getenv("TU_FILE_S3_ENDPOINT", c.FileS3Endpoint)
	c.FileS3Region = getenv("TU_FILE_S3_REGION", c.FileS3Region)
	c.FileS3AccessKey = getenv("TU_FILE_S3_ACCESS_KEY", c.FileS3AccessKey)
	c.FileS3SecretKey = getenv("TU_FILE_S3_SECRET_KEY", c.FileS3SecretKey)
	c.FileS3PathStyle = getbool("TU_FILE_S3_PATH_STYLE", c.FileS3PathStyle)
	c.FileTransferChunkKB = getint("TU_FILE_TRANSFER_CHUNK_KB", c.FileTransferChunkKB)
	c.FileTransferMaxInFlight = getint("TU_FILE_TRANSFER_MAX_IN_FLIGHT", c.FileTransferMaxInFlight)
	c.FilePreviewMaxKB = getint("TU_FILE_PREVIEW_MAX_KB", c.FilePreviewMaxKB)
	c.FileWriteMaxKB = getint("TU_FILE_WRITE_MAX_KB", c.FileWriteMaxKB)
	c.LocalTargetMode = getenv("TU_LOCAL_TARGET_MODE", c.LocalTargetMode)
	c.HostUser = getenv("TU_HOST_USER", c.HostUser)
	c.HostHome = getenv("TU_HOST_HOME", c.HostHome)
	c.SSHKnownHosts = getenv("TU_SSH_KNOWN_HOSTS", filepath.Join(c.DataDir, "known_hosts"))
	c.SSHConnectTimeoutSec = getint("TU_SSH_CONNECT_TIMEOUT_S", c.SSHConnectTimeoutSec)
	c.SSHKeepaliveSec = getint("TU_SSH_KEEPALIVE_S", c.SSHKeepaliveSec)
	c.SSHPSIntervalSec = getint("TU_SSH_PS_INTERVAL_S", c.SSHPSIntervalSec)
	c.SSHInsertProbeTimeoutMS = getint("TU_SSH_INSERT_PROBE_TIMEOUT_MS", c.SSHInsertProbeTimeoutMS)
	c.TargetPinProbeMaxInFlight = getint("TU_TARGET_PIN_PROBE_MAX_IN_FLIGHT", c.TargetPinProbeMaxInFlight)
	c.PinProbeOutputMaxKB = getint("TU_PIN_PROBE_OUTPUT_MAX_KB", c.PinProbeOutputMaxKB)
	c.AuditProbeRetentionDays = getint("TU_AUDIT_PROBE_RETENTION_DAYS", c.AuditProbeRetentionDays)
	c.FileTransferRetentionDays = getint("TU_FILE_TRANSFER_RETENTION_DAYS", c.FileTransferRetentionDays)
	c.FileTransferStagedMaxMB = getint("TU_FILE_TRANSFER_STAGED_MAX_MB", c.FileTransferStagedMaxMB)
	c.LogLevel = getenv("TU_LOG_LEVEL", c.LogLevel)
	c.SecretsKey = getenv("TU_SECRETS_KEY", c.SecretsKey)
	c.SecretsKeyRotateFrom = getenv("TU_SECRETS_KEY_ROTATE_FROM", c.SecretsKeyRotateFrom)
	c.WSMaxFrameKB = getint("TU_WS_MAX_FRAME_KB", c.WSMaxFrameKB)
	c.RateReadPerMin = getint("TU_RATE_READ_PER_MIN", c.RateReadPerMin)
	c.RateMutatePerMin = getint("TU_RATE_MUTATE_PER_MIN", c.RateMutatePerMin)
	c.TrustedProxy = getenv("TU_TRUSTED_PROXY", c.TrustedProxy)
	c.WSCompression = getenv("TU_WS_COMPRESSION", c.WSCompression)

	for _, kv := range []struct {
		key string
		dst *int
	}{
		{"TU_INSERT_MAX_IN_FLIGHT", &c.InsertMaxInFlight},
		{"TU_TARGET_PIN_PROBE_MAX_IN_FLIGHT", &c.TargetPinProbeMaxInFlight},
		{"TU_PIN_PROBE_OUTPUT_MAX_KB", &c.PinProbeOutputMaxKB},
		{"TU_NODE_ENROLL_TTL_S", &c.NodeEnrollTTLSec},
		{"TU_NODE_ENROLL_MAX_TTL_S", &c.NodeEnrollMaxTTLSec},
		{"TU_NODE_ENROLL_BUNDLE_MAX_KB", &c.NodeEnrollBundleMaxKB},
		{"TU_NODE_ENROLL_EXCHANGE_MAX_KB", &c.NodeEnrollExchangeMaxKB},
		{"TU_NODE_ENROLL_ATTEMPTS_PER_MIN", &c.NodeEnrollAttemptsPerMin},
		{"TU_NODE_MACHINE_HALF_OPEN_PER_MIN", &c.NodeMachineHalfOpenPerMin},
		{"TU_NODE_MACHINE_HALF_OPEN_MAX", &c.NodeMachineHalfOpenMax},
		{"TU_NODE_CHANNEL_REPLACE_PER_MIN", &c.NodeChannelReplacePerMin},
		{"TU_NODE_CONTROL_KEEPALIVE_S", &c.NodeControlKeepaliveSec},
		{"TU_NODE_HANDSHAKE_TIMEOUT_S", &c.NodeHandshakeTimeoutSec},
		{"TU_NODE_UNKNOWN_GRACE_S", &c.NodeUnknownGraceSec},
		{"TU_NODE_CONTROL_MAX_FRAME_KB", &c.NodeControlMaxFrameKB},
		{"TU_NODE_INVENTORY_MAX_KB", &c.NodeInventoryMaxKB},
		{"TU_NODE_OUTPUT_CREDIT_KB", &c.NodeOutputCreditKB},
		{"TU_NODE_STREAM_CHUNK_KB", &c.NodeStreamChunkKB},
		{"TU_NODE_SNAPSHOT_MAX_KB", &c.NodeSnapshotMaxKB},
		{"TU_NODE_INPUT_WINDOW_FRAMES", &c.NodeInputWindowFrames},
		{"TU_NODE_PROBE_MAX_IN_FLIGHT", &c.NodeProbeMaxInFlight},
		{"TU_NODE_CLASSIFY_TIMEOUT_MS", &c.NodeClassifyTimeoutMS},
		{"TU_NODE_DIST_MAX_ARTIFACTS", &c.NodeDistMaxArtifacts},
		{"TU_NODE_BOOTSTRAP_TIMEOUT_S", &c.NodeBootstrapTimeoutSec},
		{"TU_NODE_SSH_OP_TIMEOUT_S", &c.NodeSSHOpTimeoutSec},
		{"TU_NODE_BOOTSTRAP_ENROLL_TTL_S", &c.NodeBootstrapEnrollTTLSec},
		{"TU_NODE_CHANNEL_WAIT_S", &c.NodeChannelWaitSec},
		{"TU_NODE_DRAIN_TIMEOUT_S", &c.NodeDrainTimeoutSec},
	} {
		n, err := strictPositiveInt(kv.key, *kv.dst)
		if err != nil {
			return nil, err
		}
		*kv.dst = n
	}
	c.NodeDistDir = getenv("TU_NODE_DIST_DIR", filepath.Join(c.DataDir, "node-dist"))
	c.NodeDistBaseURL = getenv("TU_NODE_DIST_BASE_URL", c.NodeDistBaseURL)
	if c.NodeEnrollTTLSec > c.NodeEnrollMaxTTLSec {
		return nil, fmt.Errorf("TU_NODE_ENROLL_TTL_S (%d) must be <= TU_NODE_ENROLL_MAX_TTL_S (%d)",
			c.NodeEnrollTTLSec, c.NodeEnrollMaxTTLSec)
	}

	if c.SecretsKeyRotateFrom != "" && c.SecretsKey == "" {
		return nil, fmt.Errorf("TU_SECRETS_KEY_ROTATE_FROM requires TU_SECRETS_KEY — rotation needs a target key")
	}
	if c.SecretsKeyRotateFrom != "" && c.SecretsKeyRotateFrom == c.SecretsKey {
		return nil, fmt.Errorf("TU_SECRETS_KEY_ROTATE_FROM must differ from TU_SECRETS_KEY — rotation needs two distinct keys")
	}
	switch c.LocalTargetMode {
	case "host", "nsenter", "container":
	default:
		return nil, fmt.Errorf("TU_LOCAL_TARGET_MODE must be host|nsenter|container, got %q", c.LocalTargetMode)
	}
	switch c.WSCompression {
	case "off", "message", "context":
	default:
		return nil, fmt.Errorf("TU_WS_COMPRESSION must be off|message|context, got %q", c.WSCompression)
	}
	if c.PromptBuilderMCPConfigMaxKB < 1 {
		return nil, fmt.Errorf("TU_PROMPT_BUILDER_MCP_CONFIG_MAX_KB must be positive, got %d", c.PromptBuilderMCPConfigMaxKB)
	}
	if c.ProjectScanMaxFiles < 1 || c.ProjectScanMaxFileKB < 1 || c.ProjectScanMaxTotalKB < 1 || c.ProjectCorpusFileMaxKB < 1 {
		return nil, fmt.Errorf("TU_PROJECT_* scan/corpus limits must be positive")
	}
	if c.SSHConnectTimeoutSec < 1 {
		return nil, fmt.Errorf("TU_SSH_CONNECT_TIMEOUT_S must be positive, got %d", c.SSHConnectTimeoutSec)
	}
	if c.SSHKeepaliveSec < 1 {
		return nil, fmt.Errorf("TU_SSH_KEEPALIVE_S must be positive, got %d", c.SSHKeepaliveSec)
	}
	if c.SSHPSIntervalSec < 1 {
		return nil, fmt.Errorf("TU_SSH_PS_INTERVAL_S must be positive, got %d", c.SSHPSIntervalSec)
	}
	if c.SSHInsertProbeTimeoutMS < 1 {
		return nil, fmt.Errorf("TU_SSH_INSERT_PROBE_TIMEOUT_MS must be positive, got %d", c.SSHInsertProbeTimeoutMS)
	}
	if c.FileTransferStagedMaxMB < 0 {
		return nil, fmt.Errorf("TU_FILE_TRANSFER_STAGED_MAX_MB must be >= 0 (0 disables the ceiling — disk-exhaustion exposure priced as the operator's own)")
	}
	if c.FileTransferRetentionDays < 0 {
		return nil, fmt.Errorf("TU_FILE_TRANSFER_RETENTION_DAYS must be >= 0 (0 keeps every terminal row — strict append-only)")
	}
	if c.AuditProbeRetentionDays < 0 {
		return nil, fmt.Errorf("TU_AUDIT_PROBE_RETENTION_DAYS must be zero (strict append-only) or positive, got %d", c.AuditProbeRetentionDays)
	}
	if strings.TrimSpace(c.SessionSecret) == "" {
		return nil, fmt.Errorf("TU_SESSION_SECRET is required")
	}
	if c.LocalTargetMode == "nsenter" && strings.TrimSpace(c.HostUser) == "" {
		return nil, fmt.Errorf("TU_HOST_USER is required when TU_LOCAL_TARGET_MODE=nsenter")
	}
	if c.HostHome != "" && !filepath.IsAbs(c.HostHome) {
		return nil, fmt.Errorf("TU_HOST_HOME must be an absolute path, got %q", c.HostHome)
	}
	if err := os.MkdirAll(c.DataDir, 0o750); err != nil {
		return nil, err
	}
	return c, nil
}

// applyToml applies terminu.toml keys found in ./terminu.toml or $TU_DATA_DIR/terminu.toml.
// Minimal parser: [section] headers + key = "value" (env stays the primary surface).
// The search path resolves TU_DATA_DIR from the environment directly —
// data.dir can't be set by a file it still has to be found at.
func applyToml(c *Config) {
	for _, path := range []string{"./terminu.toml", filepath.Join(getenv("TU_DATA_DIR", "./data"), "terminu.toml")} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		section := ""
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = strings.Trim(line, "[]")
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key := strings.TrimSpace(k)
			if section != "" {
				key = section + "." + key
			}
			val := strings.Trim(strings.TrimSpace(v), `"'`)
			c.setToml(key, val)
		}
	}
}

func (c *Config) setToml(key, val string) {
	switch key {
	case "port":
		c.Port, _ = strconv.Atoi(val)
	case "bind":
		c.Bind = val
	case "public.url":
		c.PublicURL = val
	case "data.dir":
		c.DataDir = val
	case "sqlite.path":
		c.SQLitePath = val
	case "session.secret":
		c.SessionSecret = val
	case "admin.user":
		c.AdminUser = val
	case "admin.pass_hash":
		c.AdminPassHash = val
	case "admin.password":
		c.AdminPassword = val
	case "allowed.origins":
		c.AllowedOrigins = strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == ' ' })
	case "default.shell":
		c.DefaultShell = val
	case "session.buffer_kb":
		c.SessionBufferKB, _ = strconv.Atoi(val)
	case "max.sessions":
		c.MaxSessions, _ = strconv.Atoi(val)
	case "reconnect.window_s":
		c.ReconnectWindowSec, _ = strconv.Atoi(val)
	case "quiescence.ms":
		c.QuiescenceMS, _ = strconv.Atoi(val)
	case "scan.bottom_rows":
		c.ScanBottomRows, _ = strconv.Atoi(val)
	case "prompt.actions":
		c.PromptActions = val
	case "insert.text":
		c.InsertText = val
	case "insert.agent_composer":
		c.InsertAgentComposer = val
	case "alert.rearm_s":
		c.AlertRearmSec, _ = strconv.Atoi(val)
	case "screen.scrollback_rows":
		c.ScreenScrollback, _ = strconv.Atoi(val)
	case "llm.enabled":
		c.LLMEnabled = val == "true"
	case "llm.provider":
		c.LLMProvider = val
	case "llm.endpoint":
		c.LLMEndpoint = val
	case "llm.api_key":
		c.LLMAPIKey = val
	case "llm.model":
		c.LLMModel = val
	case "agents.enabled":
		c.AgentsEnabled = val == "true"
	case "agents.catalog":
		c.AgentsCatalog = val
	case "prompt.builder_enabled":
		c.PromptBuilderEnabled = val == "true"
	case "prompt.builder_mcp_config_max_kb":
		c.PromptBuilderMCPConfigMaxKB, _ = strconv.Atoi(val)
	case "projects.enabled":
		c.ProjectsEnabled = val == "true"
	case "project.scan_max_files":
		c.ProjectScanMaxFiles, _ = strconv.Atoi(val)
	case "project.scan_max_file_kb":
		c.ProjectScanMaxFileKB, _ = strconv.Atoi(val)
	case "project.scan_max_total_kb":
		c.ProjectScanMaxTotalKB, _ = strconv.Atoi(val)
	case "project.corpus_file_max_kb":
		c.ProjectCorpusFileMaxKB, _ = strconv.Atoi(val)
	case "docker.socket":
		c.DockerSocket = val
	case "sftp.enabled":
		c.SFTPEnabled = val == "true"
	case "sftp.port":
		c.SFTPPort, _ = strconv.Atoi(val)
	case "local.target_mode":
		c.LocalTargetMode = val
	case "host.user":
		c.HostUser = val
	case "host.home":
		c.HostHome = val
	case "ssh.known_hosts":
		c.SSHKnownHosts = val
	case "ssh.connect_timeout_s":
		c.SSHConnectTimeoutSec, _ = strconv.Atoi(val)
	case "ssh.keepalive_s":
		c.SSHKeepaliveSec, _ = strconv.Atoi(val)
	case "ssh.ps_interval_s":
		c.SSHPSIntervalSec, _ = strconv.Atoi(val)
	case "audit.probe_retention_days":
		c.AuditProbeRetentionDays, _ = strconv.Atoi(val)
	case "log.level":
		c.LogLevel = val
	case "secrets.key":
		c.SecretsKey = val
	case "secrets.key_rotate_from":
		c.SecretsKeyRotateFrom = val
	case "ws.max_frame_kb":
		c.WSMaxFrameKB, _ = strconv.Atoi(val)
	case "ws.compression":
		c.WSCompression = val
	case "rate.read_per_min":
		c.RateReadPerMin, _ = strconv.Atoi(val)
	case "rate.mutate_per_min":
		c.RateMutatePerMin, _ = strconv.Atoi(val)
	case "trusted.proxy":
		c.TrustedProxy = val
	}
}
