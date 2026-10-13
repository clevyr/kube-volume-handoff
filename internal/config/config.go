package config

import (
	"log/slog"
	"time"
)

//go:generate go tool envdoc -output ../../config.md
type Config struct {
	// Label selector for pods that opt in. Set the label on the Deployment's pod template.
	Selector string `env:"SELECTOR" envDefault:"volume-handoff.clevyr.com/enabled=true"`
	// How long a new pod must be stuck before the old ReplicaSet is scaled down.
	// Gives normal volume attach churn time to settle.
	GracePeriod time.Duration `env:"GRACE_PERIOD" envDefault:"15s"`
	// How often to recheck pending pods that were skipped, in case something else changed (e.g. a Deployment was
	// unpaused). New and updated pods are handled as soon as they change.
	ResyncPeriod time.Duration `env:"RESYNC_PERIOD" envDefault:"1m"`
	// Log what would change without scaling anything down.
	DryRun bool `env:"DRY_RUN"`

	// Log level. One of: debug, info, warn, error.
	LogLevel slog.Level `env:"LOG_LEVEL" envDefault:"info"`
	// Log format. One of: auto, json, text.
	LogFormat string `env:"LOG_FORMAT" envDefault:"auto"`
}
