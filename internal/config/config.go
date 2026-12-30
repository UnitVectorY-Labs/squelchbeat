package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds runtime configuration for all squelchbeat subcommands.
type Config struct {
	// Shared core
	DatabaseURL    string
	StorageBackend string
	LogLevel       string

	// Local storage
	StorageLocalDir string

	// S3 storage
	S3Endpoint        string
	S3Bucket          string
	S3Region          string
	S3AccessKeyID     string
	S3SecretAccessKey string
	S3PathStyle       bool

	// Optional storage registry JSON file
	StorageRegistryFile string

	// Retention
	RawRetentionDays int

	// Ingest
	IngestAddr       string
	IngestTokensFile string
	IngestMaxAudioMB int

	// Worker
	WorkerJobs                 []string
	WorkerConcurrency          int
	WorkerSTTConcurrency       int
	WorkerSTTRequestsPerMinute int
	WorkerAddr                 string
	WorkerLeaseSec             int

	// STT
	STTAPIURL                        string
	STTAPIKey                        string
	STTModel                         string
	NewsURL, NewsModel, NewsKey      string
	NewsReasoningEffort              string
	NewsConcurrency, NewsIntervalSec int
	STTPrompt                        string
	STTLanguage                      string
	STTTimeoutSec                    int

	// Web
	WebAddr              string
	WebAudioMode         string
	WebAdminEnabled      bool
	WebTrustedProxyCIDRs []string
	WebSessionKeyFile    string
	TalkgroupsFile       string
}

// Load reads configuration from SQUELCHBEAT_* environment variables with defaults.
func Load() (*Config, error) {
	c := &Config{
		DatabaseURL:                strings.TrimSpace(os.Getenv("SQUELCHBEAT_DATABASE_URL")),
		StorageBackend:             envStr("SQUELCHBEAT_STORAGE_BACKEND", "local"),
		LogLevel:                   strings.ToLower(envStr("SQUELCHBEAT_LOG_LEVEL", "info")),
		StorageLocalDir:            envStr("SQUELCHBEAT_STORAGE_LOCAL_DIR", "/data/audio"),
		S3Endpoint:                 strings.TrimSpace(os.Getenv("SQUELCHBEAT_S3_ENDPOINT")),
		S3Bucket:                   strings.TrimSpace(os.Getenv("SQUELCHBEAT_S3_BUCKET")),
		S3Region:                   envStr("SQUELCHBEAT_S3_REGION", "us-east-1"),
		S3AccessKeyID:              strings.TrimSpace(os.Getenv("SQUELCHBEAT_S3_ACCESS_KEY_ID")),
		S3SecretAccessKey:          strings.TrimSpace(os.Getenv("SQUELCHBEAT_S3_SECRET_ACCESS_KEY")),
		S3PathStyle:                envBool("SQUELCHBEAT_S3_PATH_STYLE", false),
		StorageRegistryFile:        strings.TrimSpace(os.Getenv("SQUELCHBEAT_STORAGE_REGISTRY_FILE")),
		RawRetentionDays:           envInt("SQUELCHBEAT_RAW_RETENTION_DAYS", 14),
		IngestAddr:                 envStr("SQUELCHBEAT_INGEST_ADDR", ":8082"),
		IngestTokensFile:           strings.TrimSpace(os.Getenv("SQUELCHBEAT_INGEST_TOKENS_FILE")),
		IngestMaxAudioMB:           envInt("SQUELCHBEAT_INGEST_MAX_AUDIO_MB", 32),
		WorkerJobs:                 splitCSV(envStr("SQUELCHBEAT_WORKER_JOBS", "audio_crop,stt_transcribe,blob_gc,reconcile,stt_bulk")),
		WorkerConcurrency:          envInt("SQUELCHBEAT_WORKER_CONCURRENCY", 2),
		WorkerSTTConcurrency:       envInt("SQUELCHBEAT_WORKER_STT_CONCURRENCY", 1),
		WorkerSTTRequestsPerMinute: envInt("SQUELCHBEAT_WORKER_STT_REQUESTS_PER_MINUTE", 30),
		WorkerAddr:                 envStr("SQUELCHBEAT_WORKER_ADDR", ":8083"),
		WorkerLeaseSec:             envInt("SQUELCHBEAT_WORKER_LEASE_SEC", 120),
		STTAPIURL:                  strings.TrimSpace(os.Getenv("SQUELCHBEAT_STT_API_URL")),
		STTAPIKey:                  strings.TrimSpace(os.Getenv("SQUELCHBEAT_STT_API_KEY")),
		STTModel:                   strings.TrimSpace(os.Getenv("SQUELCHBEAT_STT_MODEL")),
		NewsURL:                    strings.TrimSpace(os.Getenv("SQUELCHBEAT_NEWS_API_URL")),
		NewsModel:                  strings.TrimSpace(os.Getenv("SQUELCHBEAT_NEWS_MODEL")),
		NewsKey:                    os.Getenv("SQUELCHBEAT_NEWS_API_KEY"),
		NewsReasoningEffort:        strings.TrimSpace(os.Getenv("SQUELCHBEAT_NEWS_REASONING_EFFORT")),
		NewsConcurrency:            max(1, envInt("SQUELCHBEAT_NEWS_CONCURRENCY", 4)),
		NewsIntervalSec:            max(1, envInt("SQUELCHBEAT_NEWS_INTERVAL_SEC", 180)),
		STTPrompt:                  os.Getenv("SQUELCHBEAT_STT_PROMPT"),
		STTLanguage:                strings.TrimSpace(os.Getenv("SQUELCHBEAT_STT_LANGUAGE")),
		STTTimeoutSec:              envInt("SQUELCHBEAT_STT_TIMEOUT_SEC", 60),
		WebAddr:                    envStr("SQUELCHBEAT_WEB_ADDR", ":8081"),
		WebAudioMode:               strings.ToLower(envStr("SQUELCHBEAT_WEB_AUDIO_MODE", "proxy")),
		WebAdminEnabled:            envBool("SQUELCHBEAT_WEB_ADMIN_ENABLED", false),
		WebTrustedProxyCIDRs:       splitCSV(os.Getenv("SQUELCHBEAT_WEB_TRUSTED_PROXY_CIDRS")),
		WebSessionKeyFile:          strings.TrimSpace(os.Getenv("SQUELCHBEAT_WEB_SESSION_KEY_FILE")),
		TalkgroupsFile:             strings.TrimSpace(os.Getenv("SQUELCHBEAT_TALKGROUPS_FILE")),
	}

	if c.WorkerConcurrency < 1 {
		return nil, fmt.Errorf("SQUELCHBEAT_WORKER_CONCURRENCY must be >= 1")
	}
	if c.WorkerSTTConcurrency < 0 || c.WorkerSTTConcurrency > c.WorkerConcurrency {
		return nil, fmt.Errorf("SQUELCHBEAT_WORKER_STT_CONCURRENCY (%d) must be between 0 and SQUELCHBEAT_WORKER_CONCURRENCY (%d)", c.WorkerSTTConcurrency, c.WorkerConcurrency)
	}
	if c.WorkerLeaseSec < 20 {
		return nil, fmt.Errorf("SQUELCHBEAT_WORKER_LEASE_SEC must be >= 20")
	}
	if c.IngestMaxAudioMB < 1 {
		return nil, fmt.Errorf("SQUELCHBEAT_INGEST_MAX_AUDIO_MB must be >= 1")
	}
	if c.WebAudioMode != "proxy" && c.WebAudioMode != "presign" {
		return nil, fmt.Errorf("SQUELCHBEAT_WEB_AUDIO_MODE must be 'proxy' or 'presign'")
	}

	return c, nil
}

func envStr(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return def
	}
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
