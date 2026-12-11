package cmd

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/rancher/rke2-patcher/internal/kube"
	"github.com/rancher/rke2-patcher/internal/vex"
	cli "github.com/urfave/cli/v2"
)

const (
	registryEnvName         = "RKE2_PATCHER_REGISTRY"
	registryUsernameEnvName = "RKE2_PATCHER_REGISTRY_USERNAME"
	registryPasswordEnvName = "RKE2_PATCHER_REGISTRY_PASSWORD"
	registryCAFileEnvName   = "RKE2_PATCHER_REGISTRY_CA_FILE"
	defaultRegistryHost     = "registry.rancher.com"
	scannerModeEnvName      = "RKE2_PATCHER_SCANNER_MODE"
	defaultCVEMode          = "cluster"
	cveNamespaceEnvName     = "RKE2_PATCHER_CVE_NAMESPACE"
	defaultCVENamespaceName = "rke2-patcher"
	cveScannerImageEnvName  = "RKE2_PATCHER_CVE_SCANNER_IMAGE"
	defaultCVEScannerImage  = "aquasec/trivy:0.77.0"
	cveJobTimeoutEnvName    = "RKE2_PATCHER_CVE_JOB_TIMEOUT"
	defaultCVEJobTimeout    = 8 * time.Minute
)

type configEntry struct {
	Key       string
	Effective string
	Default   string
	Source    string
	EnvVar    string
	Sensitive bool
}

func runConfigCommand(ctx *cli.Context) error {
	if ctx.Args().Len() > 0 {
		return cli.Exit(fmt.Sprintf("unexpected extra argument(s): %s", strings.Join(ctx.Args().Slice(), " ")), usageExitCode)
	}

	entries, err := collectConfigEntries()
	if err != nil {
		return err
	}

	fmt.Println("effective configuration:")
	for _, entry := range entries {
		envVar := strings.TrimSpace(entry.EnvVar)
		if envVar == "" {
			envVar = "n/a"
		}

		effective := entry.Effective
		if entry.Sensitive && entry.Source != "default" {
			effective = "****"
		}

		fmt.Printf("- %s: %s (default: %s, source: %s, env: %s)\n", entry.Key, effective, entry.Default, entry.Source, envVar)
	}

	return nil
}

func collectConfigEntries() ([]configEntry, error) {
	registryValue, registrySource, err := resolveRegistryConfig()
	if err != nil {
		return nil, err
	}

	scannerMode, scannerModeSource, err := resolveScannerModeConfig()
	if err != nil {
		return nil, err
	}

	jobTimeout, timeoutSource, err := resolveDurationConfig(cveJobTimeoutEnvName, defaultCVEJobTimeout)
	if err != nil {
		return nil, err
	}

	vexURL, vexURLSource, err := resolveVEXURLConfig()
	if err != nil {
		return nil, err
	}

	cveNamespace, cveNamespaceSource := envOr(cveNamespaceEnvName, defaultCVENamespaceName)
	cveScannerImage, cveScannerImageSource := envOr(cveScannerImageEnvName, defaultCVEScannerImage)
	registryCAFile, registryCAFileSource := envOr(registryCAFileEnvName, "unset")
	registryUsername, registryUsernameSource := envOr(registryUsernameEnvName, "unset")
	registryPassword, registryPasswordSource := envOr(registryPasswordEnvName, "unset")

	entries := []configEntry{
		{Key: "registry", Effective: registryValue, Default: "https://" + defaultRegistryHost, Source: registrySource, EnvVar: registryEnvName},
		{Key: "registry_username", Effective: registryUsername, Default: "unset", Source: registryUsernameSource, EnvVar: registryUsernameEnvName},
		{Key: "registry_password", Effective: registryPassword, Default: "unset", Source: registryPasswordSource, EnvVar: registryPasswordEnvName, Sensitive: true},
		{Key: "registry_ca_file", Effective: registryCAFile, Default: "unset", Source: registryCAFileSource, EnvVar: registryCAFileEnvName},
		{Key: "scanner_mode", Effective: scannerMode, Default: defaultCVEMode, Source: scannerModeSource, EnvVar: scannerModeEnvName},
		{Key: "cve_namespace", Effective: cveNamespace, Default: defaultCVENamespaceName, Source: cveNamespaceSource, EnvVar: cveNamespaceEnvName},
		{Key: "cve_scanner_image", Effective: cveScannerImage, Default: defaultCVEScannerImage, Source: cveScannerImageSource, EnvVar: cveScannerImageEnvName},
		{Key: "cve_job_timeout", Effective: jobTimeout.String(), Default: defaultCVEJobTimeout.String(), Source: timeoutSource, EnvVar: cveJobTimeoutEnvName},
		{Key: "vex_url", Effective: vexURL, Default: vex.DefaultReportURL, Source: vexURLSource, EnvVar: vex.ReportURLEnv},
		{Key: "rke2_patcher_state_configmap", Effective: kube.StateConfigMapName, Default: kube.StateConfigMapName, Source: "default", EnvVar: "n/a"},
	}

	return entries, nil
}

func resolveRegistryConfig() (string, string, error) {
	rawValue, source := envOr(registryEnvName, defaultRegistryHost)
	if !strings.Contains(rawValue, "://") {
		rawValue = "https://" + rawValue
	}

	parsed, err := url.Parse(rawValue)
	if err != nil {
		return "", "", fmt.Errorf("invalid %s value %q: %w", registryEnvName, rawValue, err)
	}

	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "https" && scheme != "http" {
		return "", "", fmt.Errorf("invalid %s value %q: scheme must be http or https", registryEnvName, rawValue)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", "", fmt.Errorf("invalid %s value %q: missing registry host", registryEnvName, rawValue)
	}

	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawQuery = ""
	parsed.Fragment = ""

	return parsed.String(), source, nil
}

func resolveVEXURLConfig() (string, string, error) {
	value, err := vex.Source()
	if err != nil {
		return "", "", err
	}

	source := "default"
	if strings.TrimSpace(os.Getenv(vex.ReportURLEnv)) != "" {
		source = vex.ReportURLEnv
	}

	return value, source, nil
}

func resolveScannerModeConfig() (string, string, error) {
	mode, source := envOr(scannerModeEnvName, defaultCVEMode)
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "cluster", "local":
		return mode, source, nil
	default:
		return "", "", fmt.Errorf("invalid %s value %q: expected cluster or local", scannerModeEnvName, mode)
	}
}

func resolveDurationConfig(envName string, defaultValue time.Duration) (time.Duration, string, error) {
	raw := strings.TrimSpace(os.Getenv(envName))
	if raw == "" {
		return defaultValue, "default", nil
	}

	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, "", fmt.Errorf("invalid %s value %q: %w", envName, raw, err)
	}
	if parsed <= 0 {
		return 0, "", fmt.Errorf("invalid %s value %q: must be greater than zero", envName, raw)
	}

	return parsed, envName, nil
}

func envOr(name string, defaultValue string) (string, string) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return defaultValue, "default"
	}

	return value, name
}
