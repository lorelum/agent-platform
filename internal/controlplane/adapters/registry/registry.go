package registry

import (
	"context"
	"net/http"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	taskenv "github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
)

// RegistryClient uses the OCI client's authentication, index selection and digest
// verification rather than implementing a second registry protocol in the CP.
type RegistryClient struct {
	Transport http.RoundTripper
	Keychain  authn.Keychain
}

func (r RegistryClient) Inspect(ctx context.Context, raw string) (taskenv.Image, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ref, err := name.ParseReference(raw, name.StrictValidation)
	if err != nil {
		return taskenv.Image{}, err
	}
	keychain := r.Keychain
	if keychain == nil {
		keychain = authn.DefaultKeychain
	}
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(keychain), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}), remote.WithRetryBackoff(remote.Backoff{Duration: 100 * time.Millisecond, Factor: 2, Jitter: .1, Steps: 3})}
	transport := r.Transport
	if transport == nil {
		transport = remote.DefaultTransport
	}
	opts = append(opts, remote.WithTransport(metadataTransport{transport}))
	descriptor, err := remote.Get(ref, opts...)
	if err != nil {
		return taskenv.Image{}, err
	}
	if descriptor.MediaType.IsIndex() {
		index, err := descriptor.ImageIndex()
		if err != nil {
			return taskenv.Image{}, err
		}
		manifest, err := index.IndexManifest()
		if err != nil {
			return taskenv.Image{}, err
		}
		supported := false
		for _, child := range manifest.Manifests {
			if child.Platform != nil && child.Platform.OS == "linux" && child.Platform.Architecture == "amd64" {
				supported = true
				break
			}
		}
		if !supported {
			// An index without a matching child is a platform rejection, not an outage.
			return taskenv.Image{Reference: raw}, nil
		}
	}
	image, err := descriptor.Image()
	if err != nil {
		return taskenv.Image{}, err
	}
	cfg, err := image.ConfigFile()
	if err != nil {
		return taskenv.Image{}, err
	}
	digest, err := image.Digest()
	if err != nil {
		return taskenv.Image{}, err
	}
	return taskenv.Image{Reference: ref.Context().Digest(digest.String()).Name(), OS: cfg.OS, Architecture: cfg.Architecture}, nil
}

// Inspection downloads metadata only. Config JSON is image-controlled and must
// not turn a small manifest request into an unbounded CP allocation.
type metadataTransport struct{ http.RoundTripper }

func (t metadataTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil {
		resp.Body = http.MaxBytesReader(nil, resp.Body, 4<<20)
	}
	return resp, err
}
