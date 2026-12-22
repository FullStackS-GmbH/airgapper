package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/credentials"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	"github.com/fullstacks-gmbh/airgapper/internal/helmimages"
	"github.com/fullstacks-gmbh/airgapper/internal/logging"
)

const helmImagesLong = `Pull and render every helm resource in the config with its default values,
and collect the container images the rendered manifests reference. Charts are
only read; nothing is written to any registry.

Output modes (written to --output):

  Extraction only (default, no --target-registry):
    A list of image sources with their tags and the charts that use them,
    under the top-level key "images". It has no destination and is NOT a sync
    configuration; "airgapper sync" rejects it.

  Sync configuration (--target-registry):
    Image resources ready for "airgapper sync". Each destination is the target
    registry prefix followed by the source repository path, e.g.
    docker.io/bitnami/nginx -> registry.example.com/demo/bitnami/nginx.
    --target-credentials-ref is written as target_credentials_ref; it names a
    credential only, never the destination, and need not exist yet.

Credentials are only needed for private source charts (source_credentials_ref
or a credential named after the chart registry host).

Deprecated: --target-credentials-ref without --target-registry still uses the
reference name as the destination prefix and logs a warning. Pass the same
value to --target-registry to keep that output.`

func newHelmImagesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "images",
		Short: "Extract container image references from Helm charts",
		Long:  helmImagesLong,
		Example: `  # Extraction only: list the images of public charts
  airgapper helm images --config ./charts.config.airgapper.yaml --output images.yaml

  # Generate image sync resources for an air-gapped registry
  airgapper helm images --config ./configs/ \
    --target-registry registry.example.com/demo \
    --target-credentials-ref demo-harbor \
    --output image-sync.config.airgapper.yaml`,
		RunE: runHelmImages,
	}
	cmd.Flags().StringP("output", "o", "", "Path to write the generated YAML (env: AIRGAPPER_HELM_IMAGES_OUTPUT)")
	cmd.Flags().String("target-registry", "", "Destination prefix host[:port][/path] for generated image sync resources; without it only an image list is written (env: AIRGAPPER_HELM_IMAGES_TARGET_REGISTRY)")
	cmd.Flags().String("target-credentials-ref", "", "Credential name written as target_credentials_ref into generated resources; not resolved and never used as destination (env: AIRGAPPER_HELM_IMAGES_TARGET_CREDENTIALS_REF)")

	return cmd
}

// helmImagesTarget decides the output mode from --target-registry and
// --target-credentials-ref. A nil target means extraction-only output. The
// boolean reports the deprecated mode in which the credential reference
// doubles as the destination prefix.
func helmImagesTarget(registry, credRef string) (*helmimages.SyncTarget, bool, error) {
	credRef = strings.TrimSpace(credRef)
	switch {
	case registry != "":
		prefix, err := helmimages.ParseTargetRegistry(registry)
		if err != nil {
			return nil, false, fmt.Errorf("--target-registry: %w", err)
		}
		return &helmimages.SyncTarget{Registry: prefix, CredentialsRef: credRef}, false, nil
	case credRef != "":
		prefix, err := helmimages.ParseTargetRegistry(credRef)
		if err != nil {
			return nil, false, fmt.Errorf("--target-credentials-ref %q names a credential, not a destination; set the destination with --target-registry: %w", credRef, err)
		}
		return &helmimages.SyncTarget{Registry: prefix, CredentialsRef: credRef}, true, nil
	default:
		return nil, false, nil
	}
}

// checkSourceCredentials fails fast when a helm resource references a source
// credential that cannot be resolved, rather than reporting every version of
// the chart as skipped after a failed pull.
func checkSourceCredentials(resources []domain.Resource, store domain.CredentialStore, haveCreds bool) error {
	var errs []error
	for _, res := range resources {
		ref := res.SourceCredentialsRef
		if ref == "" {
			continue
		}
		if !haveCreds {
			errs = append(errs, fmt.Errorf("helm chart %q: source_credentials_ref %q needs a credentials file (--credentials)", res.Source.Repository, ref))
			continue
		}
		if _, err := store.ResolveByRef(ref, domain.CredentialTypeHelm); err != nil {
			errs = append(errs, fmt.Errorf("helm chart %q: source_credentials_ref: %w", res.Source.Repository, err))
		}
	}
	return errors.Join(errs...)
}

func runHelmImages(cmd *cobra.Command, _ []string) error {
	configPath := stringFlag(cmd, "config", "CONFIG")
	credsPath := stringFlag(cmd, "credentials", "CREDENTIALS")
	logFormat := stringFlag(cmd, "log-format", "LOG_FORMAT")
	targetRegistry := stringFlag(cmd, "target-registry", "HELM_IMAGES_TARGET_REGISTRY")
	targetCredRef := stringFlag(cmd, "target-credentials-ref", "HELM_IMAGES_TARGET_CREDENTIALS_REF")
	outputPath := stringFlag(cmd, "output", "HELM_IMAGES_OUTPUT")

	debug, err := boolFlag(cmd, "debug", "DEBUG")
	if err != nil {
		return err
	}

	logger := logging.NewLogger(debug, logFormat)

	if configPath == "" {
		return usage(fmt.Errorf("--config flag or AIRGAPPER_CONFIG env var is required"))
	}
	if outputPath == "" {
		return usage(fmt.Errorf("--output flag or AIRGAPPER_HELM_IMAGES_OUTPUT env var is required"))
	}

	target, legacy, err := helmImagesTarget(targetRegistry, targetCredRef)
	if err != nil {
		return usage(err)
	}
	if legacy {
		logger.Warn("deprecated: --target-credentials-ref without --target-registry uses the credential name as destination prefix",
			"target_credentials_ref", target.CredentialsRef,
			"migration", "pass --target-registry "+target.Registry)
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return usage(fmt.Errorf("load config: %w", err))
	}

	var creds []domain.Credential
	if credsPath != "" {
		if creds, err = config.LoadCredentials(credsPath); err != nil {
			return usage(fmt.Errorf("load credentials: %w", err))
		}
	}
	credStore := credentials.NewFileStore(creds)

	var helmResources []domain.Resource
	for i := range cfg.Resources {
		res := cfg.Resources[i].ToResource()
		if res.Type == domain.ResourceTypeHelm {
			helmResources = append(helmResources, res)
		}
	}

	if len(helmResources) == 0 {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No helm resources found in config.")
		return nil
	}

	if err := checkSourceCredentials(helmResources, credStore, credsPath != ""); err != nil {
		return usage(err)
	}

	ctx, cancel, err := withRunTimeout(cmd)
	if err != nil {
		return err
	}
	defer cancel()

	policy, err := retryPolicy(cmd)
	if err != nil {
		return err
	}
	extractor := helmimages.New(logger).WithRetry(policy)
	entries, skipped, err := extractor.Extract(ctx, helmResources, credStore)
	if err != nil {
		return fmt.Errorf("extract images: %w", err)
	}

	var output []byte
	if target == nil {
		output, err = helmimages.BuildImageListYAML(entries)
	} else {
		output, err = helmimages.BuildSyncConfigYAML(entries, *target)
	}
	if err != nil {
		return fmt.Errorf("build output YAML: %w", err)
	}

	if err := os.WriteFile(outputPath, output, 0o644); err != nil {
		return fmt.Errorf("write output %q: %w", outputPath, err)
	}

	out := cmd.OutOrStdout()
	if target == nil {
		_, _ = fmt.Fprintf(out, "Wrote %d images to %s (extraction only: no destination, not a sync config; set --target-registry to generate one)\n", len(entries), outputPath)
	} else {
		_, _ = fmt.Fprintf(out, "Wrote %d image sync resources with destination prefix %s to %s\n", len(entries), target.Registry, outputPath)
	}
	if legacy {
		_, _ = fmt.Fprintf(out, "\nDEPRECATED: --target-credentials-ref without --target-registry uses the credential name as destination prefix.\n  Use: --target-registry %s --target-credentials-ref %s\n", target.Registry, target.CredentialsRef)
	}

	// Loudly surface incomplete extraction. A mirror built from a partial image
	// set silently causes ImagePullBackOff in the air-gapped environment, so we
	// list every skipped version and exit non-zero to fail CI.
	if len(skipped) > 0 {
		_, _ = fmt.Fprintf(out, "\nWARNING: %d chart version(s) skipped; their images are NOT in the output:\n", len(skipped))
		for _, s := range skipped {
			_, _ = fmt.Fprintf(out, "  - %s:%s (%s)\n", s.Chart, s.Version, s.Reason)
		}
	}

	if len(entries) == 0 {
		return fmt.Errorf("no images extracted from %d helm resource(s); generated output is empty", len(helmResources))
	}
	if len(skipped) > 0 {
		return fmt.Errorf("%d chart version(s) skipped; extracted image set is incomplete", len(skipped))
	}

	return nil
}
