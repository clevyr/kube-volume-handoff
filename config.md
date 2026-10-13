# Environment Variables

## Config

 - `SELECTOR` (default: `volume-handoff.clevyr.com/enabled=true`) - Label selector for pods that opt in. Set the label on the Deployment's pod template.
 - `GRACE_PERIOD` (default: `15s`) - How long a new pod must be stuck before the old ReplicaSet is scaled down.
Gives normal volume attach churn time to settle.
 - `RESYNC_PERIOD` (default: `1m`) - How often to recheck pending pods that were skipped, in case something else changed (e.g. a Deployment was
unpaused). New and updated pods are handled as soon as they change.
 - `DRY_RUN` - Log what would change without scaling anything down.
 - `LOG_LEVEL` (default: `info`) - Log level. One of: debug, info, warn, error.
 - `LOG_FORMAT` (default: `auto`) - Log format. One of: auto, json, text.

