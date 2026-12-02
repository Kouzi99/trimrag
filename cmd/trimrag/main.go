// trimrag: a permission-aware knowledge base MCP server.
//
//	trimrag serve  -c config.yaml
//	trimrag ingest -c config.yaml [-every 5m]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/Kouzi99/trimrag/internal/authz"
	"github.com/Kouzi99/trimrag/internal/embed"
	"github.com/Kouzi99/trimrag/internal/kb"
	"github.com/Kouzi99/trimrag/internal/qdrant"
	"github.com/Kouzi99/trimrag/internal/server"
	"github.com/Kouzi99/trimrag/internal/source"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"gopkg.in/yaml.v3"
)

var version = "dev"

type Config struct {
	Listen      string `yaml:"listen"`
	ResourceURL string `yaml:"resource_url"` // public URL of /mcp, advertised in protected resource metadata
	OIDC        struct {
		Issuer          string   `yaml:"issuer"`
		JWKSURL         string   `yaml:"jwks_url"`
		Audience        string   `yaml:"audience"`
		PrincipalClaims []string `yaml:"principal_claims"`
	} `yaml:"oidc"`
	PublicPrincipal string   `yaml:"public_principal"`
	Uploaders       []string `yaml:"uploaders"`
	Approvers       []string `yaml:"approvers"`
	Qdrant          struct {
		URL        string `yaml:"url"`
		APIKey     string `yaml:"api_key"`
		Collection string `yaml:"collection"`
		Layout     string `yaml:"layout"` // shared | per_principal
	} `yaml:"qdrant"`
	Embedding struct {
		URL    string `yaml:"url"`
		APIKey string `yaml:"api_key"`
		Model  string `yaml:"model"`
	} `yaml:"embedding"`
	CacheDir string `yaml:"cache_dir"`
	Sources  []struct {
		Name                 string   `yaml:"name"`
		Type                 string   `yaml:"type"` // dir | git
		Path                 string   `yaml:"path"`
		URL                  string   `yaml:"url"`
		Branch               string   `yaml:"branch"`
		Token                string   `yaml:"token"`
		Principals           []string `yaml:"principals"`
		PrincipalsFromTopDir bool     `yaml:"principals_from_top_dir"`
	} `yaml:"sources"`
}

func load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal([]byte(os.ExpandEnv(string(b))), &c); err != nil {
		return nil, err
	}
	if c.Listen == "" {
		c.Listen = ":8000"
	}
	if c.CacheDir == "" {
		c.CacheDir = "/tmp/trimrag"
	}
	if c.Qdrant.Layout != "" && c.Qdrant.Layout != "shared" && c.Qdrant.Layout != "per_principal" {
		return nil, fmt.Errorf("qdrant.layout must be shared or per_principal")
	}
	if c.Qdrant.Collection == "" || c.Embedding.URL == "" || c.Embedding.Model == "" {
		return nil, errors.New("qdrant.collection, embedding.url and embedding.model are required")
	}
	return &c, nil
}

func service(ctx context.Context, c *Config) (*kb.Service, error) {
	st := &qdrant.Store{URL: c.Qdrant.URL, APIKey: c.Qdrant.APIKey, Prefix: c.Qdrant.Collection, PerPrincipal: c.Qdrant.Layout == "per_principal"}
	em := &embed.OpenAI{URL: c.Embedding.URL, APIKey: c.Embedding.APIKey, Model: c.Embedding.Model}
	probe, err := em.Embed(ctx, []string{"dimension probe"})
	if err != nil {
		return nil, fmt.Errorf("embedding endpoint: %w", err)
	}
	if err := st.Ensure(ctx, len(probe[0])); err != nil {
		return nil, fmt.Errorf("qdrant: %w", err)
	}
	return &kb.Service{Store: st, Embed: em, Policy: kb.Policy{Uploaders: c.Uploaders, Approvers: c.Approvers}}, nil
}

func serve(ctx context.Context, c *Config) error {
	if c.OIDC.Issuer == "" || c.OIDC.JWKSURL == "" || c.OIDC.Audience == "" || len(c.OIDC.PrincipalClaims) == 0 {
		return errors.New("oidc.issuer, oidc.jwks_url, oidc.audience and oidc.principal_claims are required")
	}
	svc, err := service(ctx, c)
	if err != nil {
		return err
	}
	v := authz.New(ctx, c.OIDC.Issuer, c.OIDC.JWKSURL, c.OIDC.Audience, c.OIDC.PrincipalClaims, c.PublicPrincipal)
	srv := server.New(svc, version)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	opts := &auth.RequireBearerTokenOptions{}
	mux := http.NewServeMux()
	if c.ResourceURL != "" {
		meta := c.ResourceURL + "/.well-known/oauth-protected-resource"
		opts.ResourceMetadataURL = meta
		mux.Handle("/.well-known/oauth-protected-resource", auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
			Resource: c.ResourceURL, AuthorizationServers: []string{c.OIDC.Issuer}}))
	}
	mux.Handle("/mcp", auth.RequireBearerToken(v.Verify, opts)(h))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	hs := &http.Server{Addr: c.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { <-ctx.Done(); hs.Shutdown(context.Background()) }()
	log.Printf("trimrag %s listening on %s (layout=%s)", version, c.Listen, c.Qdrant.Layout)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func ingest(ctx context.Context, c *Config) error {
	svc, err := service(ctx, c)
	if err != nil {
		return err
	}
	for _, s := range c.Sources {
		var docs []kb.Doc
		switch s.Type {
		case "dir":
			docs, err = source.Dir(s.Path, s.PrincipalsFromTopDir, s.Principals)
		case "git":
			docs, err = source.Git(ctx, s.URL, s.Branch, filepath.Join(c.CacheDir, s.Name), s.Token, s.Principals)
		default:
			err = fmt.Errorf("unknown type %q", s.Type)
		}
		if err != nil {
			log.Printf("source %s: %v", s.Name, err) // one broken source must not block the others
			continue
		}
		st, err := svc.Sync(ctx, s.Name, docs)
		if err != nil {
			log.Printf("source %s: %v", s.Name, err)
			continue
		}
		log.Printf("source %s: +%d ~%d =%d -%d", s.Name, st.Added, st.Updated, st.Unchanged, st.Deleted)
	}
	return nil
}

func main() {
	if len(os.Args) < 2 || (os.Args[1] != "serve" && os.Args[1] != "ingest") {
		fmt.Fprintln(os.Stderr, "usage: trimrag serve|ingest -c config.yaml [-every 5m]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	cfgPath := fs.String("c", "trimrag.yaml", "config file")
	every := fs.Duration("every", 0, "ingest: repeat at this interval")
	fs.Parse(os.Args[2:])
	c, err := load(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if os.Args[1] == "serve" {
		err = serve(ctx, c)
	} else {
		for {
			if err = ingest(ctx, c); err != nil || *every == 0 {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(*every):
			}
		}
	}
	if err != nil {
		log.Fatal(err)
	}
}
