// Package config centralizes all Viper-backed configuration for the k8s-sustain
// operator. BindGlobalFlags binds the cluster-scope settings once, on the root
// command; each subcommand has a Bind*Flags function (called from init()) for
// its own flags and a corresponding typed struct returned by a Load* function
// (called at runtime), which reads both.
package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	rolloutsv1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	sustainv1alpha1 "github.com/noony/k8s-sustain/api/v1alpha1"
	promclient "github.com/noony/k8s-sustain/internal/prometheus"
	"github.com/noony/k8s-sustain/internal/wlrcache"
)

// The bind* helpers register a pflag and bind it to a Viper key in one call.
// The key may differ from the flag name (e.g. flag "tls-cert-file" binds to key
// "webhook.tls-cert-file").

func bindString(flags *pflag.FlagSet, key, flagName, def, usage string) {
	flags.String(flagName, def, usage)
	_ = viper.BindPFlag(key, flags.Lookup(flagName))
}

func bindBool(flags *pflag.FlagSet, key, flagName string, def bool, usage string) {
	flags.Bool(flagName, def, usage)
	_ = viper.BindPFlag(key, flags.Lookup(flagName))
}

func bindInt(flags *pflag.FlagSet, key, flagName string, def int, usage string) {
	flags.Int(flagName, def, usage)
	_ = viper.BindPFlag(key, flags.Lookup(flagName))
}

func bindDuration(flags *pflag.FlagSet, key, flagName string, def time.Duration, usage string) {
	flags.Duration(flagName, def, usage)
	_ = viper.BindPFlag(key, flags.Lookup(flagName))
}

// bindStringSlice hardcodes a nil default: every caller wants "unset means
// empty list", and unparam flags a def parameter that is never anything else.
func bindStringSlice(flags *pflag.FlagSet, key, flagName, usage string) {
	flags.StringSlice(flagName, nil, usage)
	_ = viper.BindPFlag(key, flags.Lookup(flagName))
}

// bindStringArray is bindStringSlice without CSV splitting: one element per
// occurrence, verbatim, so a value may contain a comma. Use it for values whose
// grammar the caller does not control (HTTP header values).
func bindStringArray(flags *pflag.FlagSet, key, flagName, usage string) {
	flags.StringArray(flagName, nil, usage)
	_ = viper.BindPFlag(key, flags.Lookup(flagName))
}

// BindGlobalFlags registers the root command's persistent flags: the
// cluster-scope settings every subcommand must read alike. Each is one flag,
// one viper key and one env var, so no component can be configured apart from
// the others; a subcommand that does not use one ignores it.
func BindGlobalFlags(root *cobra.Command) {
	flags := root.PersistentFlags()
	flags.StringVar(&cfgFile, "config", "", "config file")
	bindBool(flags, "recommend-only", "recommend-only", false,
		"Compute recommendations but never patch workloads or mutate pods (dry-run mode)")
	bindStringSlice(flags, "excluded-namespaces", "excluded-namespaces",
		"Namespaces no Policy governs, whatever they opt into: the controller never touches their workloads, the webhook never mutates their pods, the OOM watcher ignores their kills and the dashboard shows their workloads governed by none")
	bindString(flags, "prometheus-address", "prometheus-address", "http://localhost:9090",
		"Address of the Prometheus server the controller and the dashboard query")
	bindPrometheusTransportFlags(flags)
}

var cfgFile string

// InitViper sets up Viper's env prefix and reads the --config file when
// given. Must be passed to cobra.OnInitialize().
func InitViper() {
	if cfgFile != "" {
		viper.SetConfigFile(cfgFile)
	}

	viper.SetEnvPrefix("K8SSUSTAIN")
	// Map `.` (viper subkey separator) and `-` (kebab-case flag names) to `_`
	// so env vars like K8SSUSTAIN_DASHBOARD_BIND_ADDRESS bind to keys such as
	// `dashboard.bind-address`.
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	viper.AutomaticEnv()

	if err := viper.ReadInConfig(); err == nil {
		fmt.Fprintln(os.Stderr, "Using config file:", viper.ConfigFileUsed())
	}
}

// Scheme returns the shared runtime.Scheme with all k8s-sustain types registered.
func Scheme() *runtime.Scheme {
	return scheme
}

var scheme = func() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(sustainv1alpha1.AddToScheme(s))
	utilruntime.Must(rolloutsv1alpha1.AddToScheme(s))
	return s
}()

// ClusterScope is the cluster-scope settings every subcommand reads alike,
// from the root command's persistent flags.
type ClusterScope struct {
	// RecommendOnly computes recommendations but applies none and mutates no
	// pod.
	RecommendOnly      bool
	ExcludedNamespaces []string
}

func loadClusterScope() ClusterScope {
	return ClusterScope{
		RecommendOnly:      viper.GetBool("recommend-only"),
		ExcludedNamespaces: getStringSlice("excluded-namespaces"),
	}
}

// PrometheusConnection is the cluster-scope Prometheus connection the
// controller and the dashboard query through. The webhook has none.
type PrometheusConnection struct {
	Address string
	// Transport is the auth/TLS config handed to promclient.New.
	Transport promclient.TransportConfig
}

// getStringSlice splits comma-separated env values manually: viper hands env
// values back as one raw string and GetStringSlice splits on whitespace, so
// K8SSUSTAIN_EXCLUDED_NAMESPACES=kube-system,monitoring would surface as a
// single bogus element. Flag- and file-backed values already arrive as slices.
func getStringSlice(key string) []string {
	raw, ok := viper.Get(key).(string)
	if !ok {
		return viper.GetStringSlice(key)
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func bindPrometheusTransportFlags(flags *pflag.FlagSet) {
	bindString(flags, "prometheus-bearer-token", "prometheus-bearer-token", "",
		"Static bearer token sent as `Authorization: Bearer <token>` on every Prometheus request. Mutually exclusive with --prometheus-bearer-token-file; prefer the file form for Kubernetes service-account tokens, which rotate.")
	bindString(flags, "prometheus-bearer-token-file", "prometheus-bearer-token-file", "",
		"Path to a file holding the Prometheus bearer token. Re-read on every request, so projected service-account tokens keep working across rotation.")
	bindString(flags, "prometheus-basic-auth-username", "prometheus-basic-auth-username", "",
		"Username for HTTP basic auth against Prometheus. Required whenever a password or password file is set.")
	bindString(flags, "prometheus-basic-auth-password", "prometheus-basic-auth-password", "",
		"Password for HTTP basic auth against Prometheus. Mutually exclusive with --prometheus-basic-auth-password-file.")
	bindString(flags, "prometheus-basic-auth-password-file", "prometheus-basic-auth-password-file", "",
		"Path to a file holding the Prometheus basic-auth password. Re-read on every request.")
	bindStringArray(flags, "prometheus-headers", "prometheus-headers",
		"Extra HTTP header sent on every Prometheus request, as Key=Value (e.g. X-Scope-OrgID=tenant-a for a multi-tenant Thanos/Mimir/Cortex gateway). Repeat the flag for several headers; a value may contain commas. The K8SSUSTAIN_PROMETHEUS_HEADERS env var form is comma-separated instead, so values with commas must use the flag.")
	bindString(flags, "prometheus-tls-ca-file", "prometheus-tls-ca-file", "",
		"PEM CA bundle used to verify the Prometheus server certificate. Appended to the system trust store rather than replacing it.")
	bindString(flags, "prometheus-tls-cert-file", "prometheus-tls-cert-file", "",
		"Client certificate for mutual TLS to Prometheus. Must be set together with --prometheus-tls-key-file.")
	bindString(flags, "prometheus-tls-key-file", "prometheus-tls-key-file", "",
		"Client private key for mutual TLS to Prometheus. Must be set together with --prometheus-tls-cert-file.")
	bindString(flags, "prometheus-tls-server-name", "prometheus-tls-server-name", "",
		"Overrides the SNI / certificate hostname verified against the Prometheus server certificate.")
	bindBool(flags, "prometheus-tls-insecure-skip-verify", "prometheus-tls-insecure-skip-verify", false,
		"Disable verification of the Prometheus server certificate. Insecure: the connection can be intercepted. Logs a warning at startup.")
}

// parseHeaders turns a `Key=Value` list into a header map. Only the FIRST `=`
// splits, so header values may legitimately contain `=` (base64 tenant ids,
// for instance).
func parseHeaders(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, value, found := strings.Cut(entry, "=")
		if !found {
			return nil, fmt.Errorf("invalid prometheus header %q: expected Key=Value", entry)
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("invalid prometheus header %q: empty header name", entry)
		}
		out[name] = strings.TrimSpace(value)
	}
	return out, nil
}

// loadPrometheusConnection reads the Prometheus connection keys. Only the
// --prometheus-headers grammar can fail, and it is returned as an error so no
// call site can start the process with headers silently missing — i.e.
// querying the wrong tenant.
func loadPrometheusConnection() (PrometheusConnection, error) {
	headers, err := parseHeaders(getStringSlice("prometheus-headers"))
	if err != nil {
		return PrometheusConnection{}, fmt.Errorf("invalid --prometheus-headers: %w", err)
	}
	return PrometheusConnection{
		Address: viper.GetString("prometheus-address"),
		Transport: promclient.TransportConfig{
			BearerToken:           viper.GetString("prometheus-bearer-token"),
			BearerTokenFile:       viper.GetString("prometheus-bearer-token-file"),
			BasicAuthUsername:     viper.GetString("prometheus-basic-auth-username"),
			BasicAuthPassword:     viper.GetString("prometheus-basic-auth-password"),
			BasicAuthPasswordFile: viper.GetString("prometheus-basic-auth-password-file"),
			Headers:               headers,
			TLS: promclient.TLSConfig{
				CAFile:             viper.GetString("prometheus-tls-ca-file"),
				CertFile:           viper.GetString("prometheus-tls-cert-file"),
				KeyFile:            viper.GetString("prometheus-tls-key-file"),
				ServerName:         viper.GetString("prometheus-tls-server-name"),
				InsecureSkipVerify: viper.GetBool("prometheus-tls-insecure-skip-verify"),
			},
		},
	}, nil
}

// DefaultQueryShardMaxSamples is the default --query-shard-max-samples value:
// the projected Prometheus sample budget BuildShards packs a batched query
// against. Prometheus's own --query.max-samples (default 50_000_000) REJECTS an
// over-budget query outright, failing every workload in the shard, so this
// leaves a 5x margin. Exported so internal/prometheus/shardscale_test.go can
// assert against the shipped value rather than a second literal.
const DefaultQueryShardMaxSamples = 10_000_000

// BindControllerFlags registers flags for the "start" subcommand.
func BindControllerFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	bindString(flags, "metrics-bind-address", "metrics-bind-address", ":8080", "Address the metrics endpoint binds to")
	bindString(flags, "health-probe-bind-address", "health-probe-bind-address", ":8081", "Address the health probe endpoint binds to")
	bindBool(flags, "leader-elect", "leader-elect", false, "Enable leader election for high availability")
	bindString(flags, "leader-election-id", "leader-election-id", "k8s-sustain-leader-election", "Lease name for leader election. Override when running multiple operator installs in the same cluster.")
	bindString(flags, "log-level", "log-level", "info", "Log level (debug, info, warn, error)")
	bindDuration(flags, "reconcile-interval", "reconcile-interval", 5*time.Minute, "How often policies are re-evaluated. A Recommendation stays servable for the larger of 30m and three intervals past its last computation, so a pass can run late without the webhook stopping injection. Must be greater than zero.")
	bindInt(flags, "workload-concurrency-limit", "workload-concurrency-limit", 5, "Maximum number of workloads processed in parallel per reconcile cycle")
	bindInt(flags, "policy-concurrency-limit", "policy-concurrency-limit", 10, "Maximum number of Policy objects reconciled in parallel")
	bindInt(flags, "prometheus-max-inflight", "prometheus-max-inflight", 8,
		"Maximum concurrent Prometheus queries across the whole controller. Kept below Prometheus's own --query.max-concurrency (default 20) so k8s-sustain does not starve dashboards and alerting")
	bindDuration(flags, "recycle-replacement-timeout", "recycle-replacement-timeout", 5*time.Minute,
		"How long a replacement pod may take to arrive in the eviction path: how long to wait after an eviction for the workload to have its pods back and Ready before aborting the loop, and how long a pass holds its evictions back while a pod already running the recommendation is not Ready, whatever keeps it from being Ready (it cannot be scheduled, it has not started, its readiness probe fails), before the workload is Blocked. A pod on a node that is not Ready does not count. Increase on clusters where node autoscaling (Karpenter / cluster-autoscaler) regularly takes longer than the default.")
	bindDuration(flags, "resize-deferred-timeout", "resize-deferred-timeout", 5*time.Minute,
		"How long the kubelet may defer an in-place resize that raises a request before the pod is evicted, so the scheduler can place its replacement on a node with room. Pods of kinds that are never evicted (CronJob, Job, bare Pod) keep waiting. Checked once per reconcile, so the effective delay is this timeout rounded up to a reconcile. Must be greater than zero.")
	bindDuration(flags, "recommendation-retention", "recommendation-retention", wlrcache.DefaultRetention,
		"How long a Departed identity's WorkloadRecommendation (ephemeral bare pods, deleted or terminal Jobs) is kept and its recommendation served, past its last computation. Also decides whether a RECURRING ephemeral identity is rightsized at admission on its next run: the webhook's only recommendation source is this object, so an identity whose gap between runs exceeds this window cold-starts every time. Set it above the longest expected inter-run gap (the 7d default covers weekly batch). It also bounds how long a Conflicted identity's frozen recommendation is kept and served. The dashboard shows retained entries as Departed workloads. Must be greater than zero.")
	bindBool(flags, "surge-trigger", "surge-trigger", true,
		"Start a Policy's pass within about a minute when one of its containers holds a level more than 20% above the request its pods run with (and more than 10m CPU or 15Mi memory above it), or is capped at the limit its pods run with, instead of waiting for the reconcile interval. One instant Prometheus query a minute; a Policy is sent at most once per 2 minutes, and a container starts a pass once per level it reaches. Has no effect under --recommend-only or on a cluster without in-place resize, where nothing is hurried.")
	bindInt(flags, "query-shard-max-samples", "query-shard-max-samples", DefaultQueryShardMaxSamples,
		"Projected Prometheus sample budget (containers x samples per container, summed across a shard's workloads: window-minutes for the CPU and memory queries, one per rule for the OOM query) a single batched shard query is allowed to reach before a new shard is started. Keep this under Prometheus's own --query.max-samples (default 50,000,000): that server-side limit REJECTS an over-budget query outright, failing every workload sharing the shard, not just the excess ones. The default here leaves a 5x margin.")
}

// ControllerConfig holds resolved configuration for the controller.
type ControllerConfig struct {
	ClusterScope
	Prometheus                PrometheusConnection
	MetricsBindAddress        string
	HealthProbeBindAddress    string
	LeaderElect               bool
	LeaderElectionID          string
	LogLevel                  string
	ReconcileInterval         time.Duration
	WorkloadConcurrencyLimit  int
	PolicyConcurrencyLimit    int
	PrometheusMaxInflight     int
	RecycleReplacementTimeout time.Duration
	ResizeDeferredTimeout     time.Duration
	RecommendationRetention   time.Duration
	QueryShardMaxSamples      int
	// SurgeTrigger starts a Policy's pass when one of its containers rises
	// above the request its pods run with, or is capped at their limit,
	// ahead of the interval.
	SurgeTrigger bool
}

// LoadControllerConfig reads the current Viper state and returns a
// ControllerConfig. It fails on a malformed --prometheus-headers entry, and on
// a --reconcile-interval or --recommendation-retention of zero or less: the
// controller stamps every Recommendation servable for a window derived from
// them, so either would stop the webhook injecting anything. It fails on a
// --resize-deferred-timeout of zero or less too, which would evict every pod
// the moment the kubelet defers its resize.
func LoadControllerConfig() (ControllerConfig, error) {
	prometheus, err := loadPrometheusConnection()
	if err != nil {
		return ControllerConfig{}, err
	}
	if d := viper.GetDuration("reconcile-interval"); d <= 0 {
		return ControllerConfig{}, fmt.Errorf("invalid --reconcile-interval %s: must be greater than zero", d)
	}
	if d := viper.GetDuration("recommendation-retention"); d <= 0 {
		return ControllerConfig{}, fmt.Errorf("invalid --recommendation-retention %s: must be greater than zero, "+
			"it is how long a Departed or Conflicted identity's Recommendation is served and kept", d)
	}
	if d := viper.GetDuration("resize-deferred-timeout"); d <= 0 {
		return ControllerConfig{}, fmt.Errorf("invalid --resize-deferred-timeout %s: must be greater than zero", d)
	}
	return ControllerConfig{
		ClusterScope:              loadClusterScope(),
		Prometheus:                prometheus,
		MetricsBindAddress:        viper.GetString("metrics-bind-address"),
		HealthProbeBindAddress:    viper.GetString("health-probe-bind-address"),
		LeaderElect:               viper.GetBool("leader-elect"),
		LeaderElectionID:          viper.GetString("leader-election-id"),
		LogLevel:                  viper.GetString("log-level"),
		ReconcileInterval:         viper.GetDuration("reconcile-interval"),
		WorkloadConcurrencyLimit:  viper.GetInt("workload-concurrency-limit"),
		PolicyConcurrencyLimit:    viper.GetInt("policy-concurrency-limit"),
		PrometheusMaxInflight:     viper.GetInt("prometheus-max-inflight"),
		RecycleReplacementTimeout: viper.GetDuration("recycle-replacement-timeout"),
		ResizeDeferredTimeout:     viper.GetDuration("resize-deferred-timeout"),
		RecommendationRetention:   viper.GetDuration("recommendation-retention"),
		QueryShardMaxSamples:      viper.GetInt("query-shard-max-samples"),
		SurgeTrigger:              viper.GetBool("surge-trigger"),
	}, nil
}

// BindWebhookFlags registers flags for the "webhook" subcommand.
func BindWebhookFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	bindString(flags, "webhook.tls-cert-file", "tls-cert-file", "/tls/tls.crt", "Path to TLS certificate file")
	bindString(flags, "webhook.tls-key-file", "tls-key-file", "/tls/tls.key", "Path to TLS private key file")
	bindInt(flags, "webhook.port", "port", 9443, "Port the webhook server listens on")
	bindString(flags, "webhook.log-level", "log-level", "info", "Log level (debug, info, warn, error)")
}

// WebhookConfig holds resolved configuration for the webhook server.
type WebhookConfig struct {
	ClusterScope
	TLSCertFile string
	TLSKeyFile  string
	Port        int
	LogLevel    string
}

// LoadWebhookConfig reads the current Viper state and returns a WebhookConfig.
// viper.UnmarshalKey would be tidier but does not see BindPFlag-bound nested
// keys (viper.Sub("webhook") returns nil), hence the explicit Get calls.
func LoadWebhookConfig() WebhookConfig {
	return WebhookConfig{
		ClusterScope: loadClusterScope(),
		TLSCertFile:  viper.GetString("webhook.tls-cert-file"),
		TLSKeyFile:   viper.GetString("webhook.tls-key-file"),
		Port:         viper.GetInt("webhook.port"),
		LogLevel:     viper.GetString("webhook.log-level"),
	}
}

// BindDashboardFlags registers flags for the "dashboard" subcommand.
func BindDashboardFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	bindString(flags, "dashboard.bind-address", "bind-address", ":8090", "Address the dashboard server listens on")
	bindString(flags, "dashboard.log-level", "log-level", "info", "Log level (debug, info, warn, error)")
	bindStringSlice(flags, "dashboard.cors-allowed-origins", "cors-allowed-origins", "Allowed CORS origins (e.g. http://localhost:3000). Empty (default) means same-origin only. Use * to allow all.")
}

// DashboardConfig holds resolved configuration for the dashboard server.
type DashboardConfig struct {
	ClusterScope
	Prometheus         PrometheusConnection
	BindAddress        string
	LogLevel           string
	CORSAllowedOrigins []string
}

// LoadDashboardConfig reads the current Viper state and returns a
// DashboardConfig. It fails only on a malformed --prometheus-headers entry.
// See LoadWebhookConfig for why we avoid viper.UnmarshalKey here.
func LoadDashboardConfig() (DashboardConfig, error) {
	prometheus, err := loadPrometheusConnection()
	if err != nil {
		return DashboardConfig{}, err
	}
	return DashboardConfig{
		ClusterScope:       loadClusterScope(),
		Prometheus:         prometheus,
		BindAddress:        viper.GetString("dashboard.bind-address"),
		LogLevel:           viper.GetString("dashboard.log-level"),
		CORSAllowedOrigins: getStringSlice("dashboard.cors-allowed-origins"),
	}, nil
}
