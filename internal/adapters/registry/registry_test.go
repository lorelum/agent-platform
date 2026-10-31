package registry

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestRegistryReadsActualManifestAndConfig(t *testing.T) {
	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer server.Close()
	for _, arch := range []string{"amd64", "arm64"} {
		image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: arch})
		if err != nil {
			t.Fatal(err)
		}
		tag, err := name.NewTag(strings.TrimPrefix(server.URL, "http://") + "/task:" + arch)
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(tag, image, remote.WithContext(context.Background())); err != nil {
			t.Fatal(err)
		}
		hash, err := image.Digest()
		if err != nil {
			t.Fatal(err)
		}
		ref := tag.Context().Digest(hash.String()).Name()
		got, err := (RegistryClient{Keychain: authn.NewMultiKeychain()}).Inspect(t.Context(), ref)
		if err != nil || got.Reference != ref || got.OS != "linux" || got.Architecture != arch {
			t.Fatalf("manifest platform/digest: %+v %v", got, err)
		}
	}
}

func TestRegistryRejectsIndexWithoutLinuxAMD64(t *testing.T) {
	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer server.Close()
	image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: image, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}})
	tag, err := name.NewTag(strings.TrimPrefix(server.URL, "http://") + "/task:index")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, index, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
	digest, err := index.Digest()
	if err != nil {
		t.Fatal(err)
	}
	got, err := (RegistryClient{Keychain: authn.NewMultiKeychain()}).Inspect(t.Context(), tag.Context().Digest(digest.String()).Name())
	if err != nil || got.OS == "linux" && got.Architecture == "amd64" {
		t.Fatalf("unsupported index accepted: %+v %v", got, err)
	}
}

func TestRegistryMetadataReadIsBounded(t *testing.T) {
	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer server.Close()
	image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "amd64", Config: v1.Config{Env: []string{"LARGE=" + strings.Repeat("x", 5<<20)}}})
	if err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag(strings.TrimPrefix(server.URL, "http://") + "/task:large")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, image, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
	if _, err := (RegistryClient{Keychain: authn.NewMultiKeychain()}).Inspect(t.Context(), tag.Name()); err == nil {
		t.Fatal("unbounded image-controlled config accepted")
	}
}
