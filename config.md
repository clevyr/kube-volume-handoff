# Environment Variables

## Config

 - `SELECTOR` (default: `volume-handoff.clevyr.com/enabled=true`) - Label selector for pods that opt in. Set the label on the Deployment's pod template.
 - `GRACE_PERIOD` (default: `15s`) - How long a new pod must be stuck before the old ReplicaSet is scaled down.
Gives normal volume attach churn time to settle.
 - `INTERVAL` (default: `15s`) - How often to check for stuck rollouts.
 - `DRY_RUN` - Log what would change without scaling anything down.
 - `LOG_LEVEL` (default: `info`) - Log level. One of: debug, info, warn, error.
 - `LOG_FORMAT` (default: `auto`) - Log format. One of: auto, json, text.

