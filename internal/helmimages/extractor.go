// Package helmimages extracts container image references from rendered Helm charts.
package helmimages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strings"

	"go.podman.io/image/v5/docker/reference"
	"gopkg.in/yaml.v3"
	"helm.sh/helm/v4/pkg/chart/common"
	chartutil "helm.sh/helm/v4/pkg/chart/common/util"
	helmloader "helm.sh/helm/v4/pkg/chart/v2/loader"
	chartv2util "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/engine"

	"github.com/fullstacks-gmbh/airgapper/internal/domain"
	helmtransport "github.com/fullstacks-gmbh/airgapper/internal/transport/helm"
	"github.com/fullstacks-gmbh/airgapper/internal/transport/retry"
)

// ImageEntry represents a unique container image source with all tags
// found across rendered Helm charts.
type ImageEntry struct {
	Registry   string
	Repository string
	Tags       []TagEntry
}

// TagEntry holds a single image tag and the Helm chart references that use it.
type TagEntry struct {
	Tag     string
	Sources []string // e.g. ["bitnamicharts/nginx:18.3.5"]
}

// SkippedVersion records a chart version that could not be processed. A
// non-empty slice of these means the extracted image set is incomplete, which
// for an air-gapped mirror risks missing images at runtime.
type SkippedVersion struct {
	Chart   string
	Version string
	Reason  string
}

// Extractor pulls Helm charts, renders them, and extracts container image references.
type Extractor struct {
	transporter *helmtransport.Transporter
	logger      *slog.Logger
}

// New creates a new Extractor.
func New(logger *slog.Logger) *Extractor {
	return &Extractor{
		transporter: helmtransport.New(logger),
		logger:      logger,
	}
}

// WithRetry sets the retry policy for chart downloads and returns e.
func (e *Extractor) WithRetry(p retry.Policy) *Extractor {
	e.transporter.WithRetry(p)
	return e
}

// Extract processes all Helm resources, renders each chart version with default
// values, and returns a deduplicated list of image entries in insertion order.
// Any chart version that cannot be pulled, loaded, or rendered is logged as a
// warning, skipped, and reported in the returned SkippedVersion slice so callers
// can surface incomplete extractions.
func (e *Extractor) Extract(ctx context.Context, resources []domain.Resource, credStore domain.CredentialStore) ([]ImageEntry, []SkippedVersion, error) {
	var imageOrder []string
	var skipped []SkippedVersion
	tagOrder := map[string][]string{}
	sources := map[string]map[string][]string{}

	addImage := func(registry, repository, tag, source string) {
		key := registry + "/" + repository
		if _, ok := sources[key]; !ok {
			imageOrder = append(imageOrder, key)
			sources[key] = map[string][]string{}
		}
		if _, ok := sources[key][tag]; !ok {
			tagOrder[key] = append(tagOrder[key], tag)
		}
		for _, s := range sources[key][tag] {
			if s == source {
				return
			}
		}
		sources[key][tag] = append(sources[key][tag], source)
	}

	for _, res := range resources {
		if res.Type != domain.ResourceTypeHelm {
			continue
		}
		chartRef := res.Source.Repository

		for _, version := range res.Versions {
			data, err := e.transporter.PullChartBytes(ctx, res, version, credStore)
			if err != nil {
				e.logger.Warn("skipping chart version: pull failed", "chart", chartRef, "version", version, "error", err)
				skipped = append(skipped, SkippedVersion{Chart: chartRef, Version: version, Reason: "pull failed: " + err.Error()})
				continue
			}

			ch, err := helmloader.LoadArchive(bytes.NewReader(data))
			if err != nil {
				e.logger.Warn("skipping chart version: load failed", "chart", chartRef, "version", version, "error", err)
				skipped = append(skipped, SkippedVersion{Chart: chartRef, Version: version, Reason: "load failed: " + err.Error()})
				continue
			}

			// Mirror `helm template` with no user values: drop subcharts
			// disabled by their condition or tags and apply import-values
			// before rendering, so disabled subcharts neither fail the
			// version nor contribute images.
			userVals := common.Values{}
			if err := chartv2util.ProcessDependencies(ch, userVals); err != nil {
				e.logger.Warn("skipping chart version: process dependencies failed", "chart", chartRef, "version", version, "error", err)
				skipped = append(skipped, SkippedVersion{Chart: chartRef, Version: version, Reason: "process dependencies failed: " + err.Error()})
				continue
			}

			vals, err := chartutil.ToRenderValues(ch, userVals, common.ReleaseOptions{
				Name:      ch.Name(),
				Namespace: "default",
				Revision:  1,
				IsInstall: true,
			}, nil)
			if err != nil {
				e.logger.Warn("skipping chart version: render values failed", "chart", chartRef, "version", version, "error", err)
				skipped = append(skipped, SkippedVersion{Chart: chartRef, Version: version, Reason: "render values failed: " + err.Error()})
				continue
			}

			rendered, err := engine.Render(ch, vals)
			if err != nil {
				e.logger.Warn("skipping chart version: render failed", "chart", chartRef, "version", version, "error", err)
				skipped = append(skipped, SkippedVersion{Chart: chartRef, Version: version, Reason: "render failed: " + err.Error()})
				continue
			}

			label := fmt.Sprintf("%s:%s", chartRef, version)
			for name, content := range rendered {
				if !isRenderedManifest(name) {
					continue
				}
				refs, err := ExtractImagesFromYAML(content)
				if err != nil {
					e.logger.Warn("chart version has malformed rendered YAML", "chart", chartRef, "version", version, "error", err)
					skipped = append(skipped, SkippedVersion{Chart: chartRef, Version: version, Reason: err.Error()})
				}
				for _, ref := range refs {
					reg, repo, tag := ParseImageRef(ref)
					if isDigestPinned(ref) {
						// A digest-pinned image cannot be mirrored by tag; say so
						// instead of leaving it out of the result unnoticed.
						e.logger.Warn("skipping digest-pinned image", "chart", chartRef, "version", version, "image", ref)
						skipped = append(skipped, SkippedVersion{Chart: chartRef, Version: version, Reason: fmt.Sprintf("image %q is pinned by digest and cannot be mirrored by tag", ref)})
						continue
					}
					if tag == "" || reg == "" {
						continue
					}
					addImage(reg, repo, tag, label)
				}
			}
		}
	}

	entries := make([]ImageEntry, 0, len(imageOrder))
	for _, key := range imageOrder {
		parts := strings.SplitN(key, "/", 2)
		reg, repo := parts[0], parts[1]
		tags := make([]TagEntry, 0, len(tagOrder[key]))
		for _, tag := range tagOrder[key] {
			tags = append(tags, TagEntry{Tag: tag, Sources: sources[key][tag]})
		}
		entries = append(entries, ImageEntry{Registry: reg, Repository: repo, Tags: tags})
	}
	return entries, skipped, nil
}

// isRenderedManifest reports whether a file rendered by engine.Render holds
// Kubernetes manifests, using the rules of Helm's install and template
// actions: NOTES.txt (of the chart or any subchart) is plain text shown to
// the user, and partials (files whose name starts with "_") only define
// templates. Everything else is parsed as YAML, as Helm does.
func isRenderedManifest(name string) bool {
	base := path.Base(name)
	return !strings.HasSuffix(name, notesFileSuffix) && !strings.HasPrefix(base, "_")
}

// notesFileSuffix matches Helm's action package, which treats any rendered
// file ending in NOTES.txt as release notes.
const notesFileSuffix = "NOTES.txt"

// ParseImageRef parses an image reference string into registry, repository, and
// tag. Docker Hub short names are expanded: "nginx" → docker.io, library/nginx,
// latest. Returns empty tag for digest references (which cannot be mirrored by
// tag), signalling the caller to skip them.
func ParseImageRef(ref string) (registry, repository, tag string) {
	named, err := reference.ParseNormalizedNamed(strings.TrimSpace(ref))
	if err != nil {
		return "", ref, ""
	}
	registry = reference.Domain(named)
	repository = reference.Path(named)

	// Digest-pinned references cannot be mirrored by tag; skip them.
	if _, isCanonical := named.(reference.Canonical); isCanonical {
		return registry, repository, ""
	}

	// TagNameOnly defaults an untagged reference to ":latest".
	if tagged, ok := reference.TagNameOnly(named).(reference.Tagged); ok {
		return registry, repository, tagged.Tag()
	}
	return registry, repository, ""
}

// isDigestPinned reports whether ref is a valid reference that carries a digest.
func isDigestPinned(ref string) bool {
	named, err := reference.ParseNormalizedNamed(strings.TrimSpace(ref))
	if err != nil {
		return false
	}
	_, ok := named.(reference.Digested)
	return ok
}

// ExtractImagesFromYAML walks all YAML documents in content and returns the
// values of every "image:" scalar key found. If a document is malformed the
// images found before it are returned together with the error, so the caller
// can report the extraction as incomplete.
func ExtractImagesFromYAML(content string) ([]string, error) {
	var images []string
	dec := yaml.NewDecoder(strings.NewReader(content))
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return images, nil
			}
			return images, fmt.Errorf("parse rendered YAML: %w", err)
		}
		if doc.Kind == 0 {
			continue
		}
		walkYAMLNode(&doc, &images)
	}
}

func walkYAMLNode(node *yaml.Node, images *[]string) {
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			val := node.Content[i+1]
			if key.Value == "image" && val.Kind == yaml.ScalarNode && val.Value != "" {
				*images = append(*images, val.Value)
			}
			walkYAMLNode(val, images)
		}
		return
	}
	for _, child := range node.Content {
		walkYAMLNode(child, images)
	}
}
