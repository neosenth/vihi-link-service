package config

import "testing"

func TestValidateRequiresExplicitShareDependenciesInCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("FEED_SERVICE_URL", "")
	t.Setenv("USER_SERVICE_URL", "")
	t.Setenv("NATS_SUBJECT_EVENTS", "")
	t.Setenv("NATS_SUBJECT_CONTENT_EVENTS", "")
	t.Setenv("NATS_DURABLE", "")

	cfg := &Config{
		Service:  ServiceConfig{Port: 8010, MaxHeaderBytes: 1 << 20},
		Database: DatabaseConfig{User: "user", Password: "secret"},
		Share: ShareConfig{
			BaseURL:              "https://dev.vihi.neosenth.com",
			MaxCreateBodyBytes:   1 << 20,
			PreviewCacheTTL:      5,
			PreviewCacheStaleTTL: 10,
		},
		NATS: NATSConfig{
			SubjectEvents:        "vihi.share.events.v1",
			SubjectContentEvents: "vihi.content.events.v1",
			Durable:              "share-link-service",
		},
		Dependencies: DependenciesConfig{
			FeedServiceURL:              "http://localhost:8007",
			UserServiceURL:              "http://localhost:8001",
			ShareCreateAuthEnabled:      true,
			FeedCircuitFailureThreshold: 1,
		},
		Redis: RedisConfig{Mode: "standalone", Addr: "redis:6379"},
	}

	if err := cfg.validate(); err == nil {
		t.Fatal("expected validation error when share-link dependencies are not explicitly configured in Kubernetes")
	}
}

func TestValidateAllowsClusterShareDependencies(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("FEED_SERVICE_URL", "http://feed-service:8007")
	t.Setenv("USER_SERVICE_URL", "http://user-service:8001")
	t.Setenv("NATS_SUBJECT_EVENTS", "vihi.share.events.v1")
	t.Setenv("NATS_SUBJECT_CONTENT_EVENTS", "vihi.content.events.v1")
	t.Setenv("NATS_DURABLE", "share-link-service")

	cfg := &Config{
		Service:  ServiceConfig{Port: 8010, MaxHeaderBytes: 1 << 20},
		Database: DatabaseConfig{User: "user", Password: "secret"},
		Share: ShareConfig{
			BaseURL:              "https://dev.vihi.neosenth.com",
			MaxCreateBodyBytes:   1 << 20,
			PreviewCacheTTL:      5 * 60 * 1e9,
			PreviewCacheStaleTTL: 10 * 60 * 1e9,
		},
		NATS: NATSConfig{
			SubjectEvents:        "vihi.share.events.v1",
			SubjectContentEvents: "vihi.content.events.v1",
			Durable:              "share-link-service",
		},
		Dependencies: DependenciesConfig{
			FeedServiceURL:              "http://feed-service:8007",
			UserServiceURL:              "http://user-service:8001",
			ShareCreateAuthEnabled:      true,
			FeedCircuitFailureThreshold: 1,
		},
		Redis: RedisConfig{Mode: "standalone", Addr: "redis:6379"},
	}

	if err := cfg.validate(); err != nil {
		t.Fatalf("expected cluster dependencies to validate, got %v", err)
	}
}
