//go:build realstack

// Package realstack runs the gateway's published image shape against a real
// Django, its real database and its real search. The integration suite's fake
// Django only behaves the way its author expects, so what it cannot catch is
// a wrong belief about Django; these tests can.
//
// A clean Django takes minutes to migrate, so these run before a release and
// on a schedule (.github/workflows/real-stack.yml), not on every pull request.
package realstack

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Hosts of the store. `.localhost` is what Django's seed command accepts
// as non-production.
const (
	storeHost = "demostore.localhost"
	aliasHost = "alias.demostore.localhost"
	apiHost   = "api.demostore.localhost"

	// platformHost resolves to the public schema; a domain needs two labels.
	platformHost = "platform.localhost"

	// connectHost is where a store's staff connect an AI app: Django's
	// staff issuer, on the public schema.
	connectHost = "connect.localhost"
)

const (
	postgresImage = "postgres:18.7-alpine3.25"
	redisImage    = "redis:8-alpine"
	rabbitImage   = "rabbitmq:4.4.2-alpine"
	meiliImage    = "getmeili/meilisearch:v1.60.2"
	profileImage  = "busybox:1.38"
)

// startupDeadline bounds a service coming up; a management command gets longer.
const startupDeadline = 5 * time.Minute

// gatewayRedisDB is the Redis database the gateway keeps its records in;
// Django's are in another.
const gatewayRedisDB = "1"

// paymentHosts are every host Django calls for the store's online pay way
// in demo mode (VivaWalletPaymentProvider): its OAuth token and payment
// page, and the Basic API that reads an order's payment sessions back. The
// stack leads them to a container that serves nothing there, so an order is
// placed and its payment page is refused at once, and no run reaches the
// provider.
var paymentHosts = []string{
	"demo-accounts.vivapayments.com", "demo-api.vivapayments.com",
	"demo.vivapayments.com",
}

// carrierDead is where Django sends every carrier API call it could make
// in this stack: the profile container, which serves nothing on that
// port, so a call is refused at once and no run reaches a carrier.
// testdata/seed.py refuses to seed the carriers' placeholder credentials
// unless every carrier URL Django reads is this.
const carrierDead = "http://profile:9"

// stubPort is where the profile container serves its files.
const stubPort = "8090"

// storefrontURL is where Django asks the storefront for the catalogue every
// page-builder save is validated against. The storefront does not run here:
// the profile container answers for it, with catalogueFile. Django's cache
// purge reads the same base URL, and stays off here, as it was: it also
// needs NUXT_CACHE_PURGE_TOKEN, which this stack does not set.
const storefrontURL = "http://storefront:" + stubPort

// tenantCacheTTL is how long the gateway keeps a store's settings here
// (TENANT_CACHE_TTL): short, so a test that switches a store setting waits
// little for the gateway to see it.
const tenantCacheTTL = 30 * time.Second

// staffAIAccess is the Django shell script that switches the store's staff
// AI access on or off.
func staffAIAccess(on bool) string {
	value := "False"
	if on {
		value = "True"
	}
	return `
from django_tenants.utils import schema_context
from extra_settings.models import Setting
with schema_context("demostore"):
    Setting.objects.update_or_create(
        name="STAFF_AI_ACCESS_ENABLED",
        defaults={"value_type": "bool", "value_bool": ` + value + `})
`
}

// catalogueFile is the storefront's catalogue for a store without a design
// of its own, as the Django release pins it (its seeds are derived from it,
// and Django's drift check holds it to the storefront). Relative to the
// image's working directory.
const catalogueFile = "src/builder/catalogues/default.json"

//go:embed testdata/seed.py
var seedScript string

// seeded is what testdata/seed.py prints.
type seeded struct {
	ACPToken      string `json:"acpToken"`
	LinkedToken   string `json:"linkedToken"`
	ForeignToken  string `json:"foreignToken"`
	BuyerEmail    string `json:"buyerEmail"`
	BuyerPassword string `json:"buyerPassword"`
}

// stack is the running system every test shares.
type stack struct {
	gatewayURL string
	profileURL string
	// signer is the platform every /mcp call is signed as, and other a
	// second platform, for what one platform may not do to another's.
	signer, other platform
	django        testcontainers.Container
	gateway       testcontainers.Container
	redis         testcontainers.Container
	seeded        seeded
	// secret is the internal secret Django and the gateway share, for a
	// test that calls Django as the gateway does.
	secret string
}

// printLogs shows what the services said, for a failed run in CI. Everything
// in this stack is throwaway, so nothing here is a secret worth hiding.
func (s *stack) printLogs(ctx context.Context) {
	for name, c := range map[string]testcontainers.Container{
		"django": s.django, "gateway": s.gateway,
	} {
		out, err := containerLogs(ctx, c)
		if err != nil {
			log.Printf("real stack: %s logs: %v", name, err)
			continue
		}
		log.Printf("real stack: %s logs:\n%s", name, tail(out))
	}
}

var running *stack

func TestMain(m *testing.M) {
	ctx := context.Background()
	s, cleanup, err := startStack(ctx)
	if err != nil {
		cleanup()
		log.Fatalf("real stack: %v", err)
	}
	running = s
	code := m.Run()
	if code != 0 {
		s.printLogs(ctx)
	}
	cleanup()
	os.Exit(code)
}

func requiredEnv(name string) (string, error) {
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return v, nil
}

func randomHex() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// randomKEK is a fresh SIGNING_KEY_ENCRYPTION_KEY: 32 bytes, base64.
func randomKEK() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func oidcKey() (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type: "PRIVATE KEY", Bytes: der,
	})), nil
}

func startStack(ctx context.Context) (*stack, func(), error) {
	var containers []testcontainers.Container
	var removeNetwork func()
	var removeKeys []func()
	cleanup := func() {
		for _, c := range containers {
			_ = testcontainers.TerminateContainer(c)
		}
		if removeNetwork != nil {
			removeNetwork()
		}
		for _, remove := range removeKeys {
			remove()
		}
	}

	djangoImage, err := requiredEnv("REALSTACK_DJANGO_IMAGE")
	if err != nil {
		return nil, cleanup, err
	}
	gatewayImage, err := requiredEnv("REALSTACK_GATEWAY_IMAGE")
	if err != nil {
		return nil, cleanup, err
	}

	nw, err := network.New(ctx)
	if err != nil {
		return nil, cleanup, fmt.Errorf("network: %w", err)
	}
	removeNetwork = func() { _ = nw.Remove(ctx) }

	startAs := func(
		image string, aliases []string,
		opts ...testcontainers.ContainerCustomizer,
	) (testcontainers.Container, error) {
		c, err := testcontainers.Run(ctx, image, append(opts,
			network.WithNetwork(aliases, nw))...)
		if c != nil {
			containers = append(containers, c)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", aliases[0], err)
		}
		return c, nil
	}
	start := func(
		image, alias string, opts ...testcontainers.ContainerCustomizer,
	) (testcontainers.Container, error) {
		return startAs(image, []string{alias}, opts...)
	}

	meiliKey := randomHex()
	secret := randomHex()
	key, err := oidcKey()
	if err != nil {
		return nil, cleanup, err
	}

	// fsync off: a throwaway database, and migrating is most of the run.
	if _, err := start(postgresImage, "postgres",
		testcontainers.WithEnv(map[string]string{
			"POSTGRES_USER": "realstack", "POSTGRES_PASSWORD": "realstack",
			"POSTGRES_DB": "realstack",
		}),
		testcontainers.WithCmd("postgres", "-c", "fsync=off",
			"-c", "full_page_writes=off"),
		testcontainers.WithWaitStrategyAndDeadline(startupDeadline,
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2)),
	); err != nil {
		return nil, cleanup, err
	}
	redis, err := start(redisImage, "redis",
		testcontainers.WithWaitStrategyAndDeadline(startupDeadline,
			wait.ForLog("Ready to accept connections")),
	)
	if err != nil {
		return nil, cleanup, err
	}
	if _, err := start(rabbitImage, "rabbitmq",
		testcontainers.WithWaitStrategyAndDeadline(startupDeadline,
			wait.ForLog("Server startup complete")),
	); err != nil {
		return nil, cleanup, err
	}
	if _, err := start(meiliImage, "meilisearch",
		testcontainers.WithEnv(map[string]string{
			"MEILI_MASTER_KEY": meiliKey, "MEILI_ENV": "development",
		}),
		testcontainers.WithExposedPorts("7700/tcp"),
		testcontainers.WithWaitStrategyAndDeadline(startupDeadline,
			wait.ForHTTP("/health").WithPort("7700/tcp")),
	); err != nil {
		return nil, cleanup, err
	}

	djangoEnv := map[string]string{
		"SYSTEM_ENV":                    "dev",
		"SECRET_KEY":                    randomHex(),
		"DB_HOST":                       "postgres",
		"DB_NAME":                       "realstack",
		"DB_USER":                       "realstack",
		"DB_PASSWORD":                   "realstack",
		"REDIS_HOST":                    "redis",
		"CELERY_BROKER_URL":             "amqp://guest:guest@rabbitmq:5672//",
		"MEILI_HOST":                    "meilisearch",
		"MEILI_MASTER_KEY":              meiliKey,
		"AGENT_GATEWAY_INTERNAL_SECRET": secret,
		"AGENT_GATEWAY_INTERNAL_URL":    "http://gateway:8080",
		"IDP_OIDC_PRIVATE_KEY":          key,
		"STAFF_CONNECT_HOST":            connectHost,
		"NUXT_INTERNAL_BASE_URL":        storefrontURL,
		// Every carrier host, so the placeholder credentials the seed
		// gives the store reach no carrier (carrierDead). No Celery
		// worker runs in this stack, so no carrier task runs either.
		"ACS_API_BASE_URL":                        carrierDead,
		"BOXNOW_STAGE_API_BASE_URL":               carrierDead,
		"BOXNOW_STAGE_LOCATION_API_BASE_URL":      carrierDead,
		"BOXNOW_PRODUCTION_API_BASE_URL":          carrierDead,
		"BOXNOW_PRODUCTION_LOCATION_API_BASE_URL": carrierDead,
		"REALSTACK_CARRIER_DEAD_URL":              carrierDead,
	}
	// A one-off management command, in a container of its own.
	manage := func(
		extra []testcontainers.ContainerCustomizer, args ...string,
	) (string, error) {
		name := args[0]
		cmd := append([]string{".venv/bin/python", "manage.py"}, args...)
		opts := append([]testcontainers.ContainerCustomizer{
			testcontainers.WithEnv(djangoEnv),
			testcontainers.WithCmd(cmd...),
			testcontainers.WithWaitStrategyAndDeadline(20*time.Minute,
				wait.ForExit()),
			network.WithNetwork([]string{"manage"}, nw),
		}, extra...)
		started := time.Now()
		c, err := testcontainers.Run(ctx, djangoImage, opts...)
		if c != nil {
			defer func() { _ = testcontainers.TerminateContainer(c) }()
		}
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		out, err := containerLogs(ctx, c)
		if err != nil {
			return "", fmt.Errorf("%s logs: %w", name, err)
		}
		state, err := c.State(ctx)
		if err != nil {
			return "", fmt.Errorf("%s state: %w", name, err)
		}
		log.Printf("real stack: %s took %s", name,
			time.Since(started).Round(time.Second))
		if state.ExitCode != 0 {
			return "", fmt.Errorf("%s exited %d:\n%s", name, state.ExitCode, tail(out))
		}
		return out, nil
	}

	if _, err := manage(nil, "migrate_schemas", "--noinput"); err != nil {
		return nil, cleanup, err
	}
	// The host the gateway resolves stores on: a platform tenant's.
	if _, err := manage(nil, "bootstrap_platform",
		"--domain", platformHost); err != nil {
		return nil, cleanup, err
	}
	if _, err := manage(nil, "tenant_create",
		"--name", "Demostore", "--slug", "demostore", "--schema", "demostore",
		"--domain", storeHost, "--extra-domains", aliasHost, apiHost,
		"--owner-email", "owner@realstack.test", "--store-name", "Demostore",
	); err != nil {
		return nil, cleanup, err
	}
	// `pages` validates against the storefront's catalogue, which is
	// served only once the backend runs (catalogueFile).
	if _, err := manage(nil, "seed_demo_store", "--schema", "demostore",
		"--skip", "pages"); err != nil {
		return nil, cleanup, err
	}
	// The demo store lets its team connect an AI app to /mcp/admin (off
	// by default). Set before the gateway first resolves the store, which
	// it then keeps for tenantCacheTTL.
	if _, err := manage(nil, "shell", "-c", staffAIAccess(true)); err != nil {
		return nil, cleanup, err
	}
	if _, err := manage(nil, "meilisearch_sync_all_indexes",
		"--all-tenants"); err != nil {
		return nil, cleanup, err
	}
	out, err := manage([]testcontainers.ContainerCustomizer{
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader:            strings.NewReader(seedScript),
			ContainerFilePath: "/tmp/seed.py",
			FileMode:          0o644,
		}),
	}, "shell", "-c", `exec(open("/tmp/seed.py").read())`)
	if err != nil {
		return nil, cleanup, err
	}
	data, err := parseSeeded(out)
	if err != nil {
		return nil, cleanup, err
	}

	// Static files are collected at start, as the deployment's init container
	// does: Django's pages need their manifest.
	django, err := start(djangoImage, "backend",
		testcontainers.WithEnv(djangoEnv),
		testcontainers.WithCmd("sh", "-c",
			".venv/bin/python manage.py collectstatic --noinput && "+
				"exec .venv/bin/gunicorn -c gunicorn.conf.py asgi:application"),
		testcontainers.WithExposedPorts("8000/tcp"),
		// Django redirects plain http to https unless the proxy says it was
		// https, as the ingress does.
		testcontainers.WithWaitStrategyAndDeadline(startupDeadline,
			wait.ForHTTP("/api/v1/health/live").WithPort("8000/tcp").
				WithHeaders(map[string]string{"X-Forwarded-Proto": "https"})),
	)
	if err != nil {
		return nil, cleanup, err
	}

	signer, signerProfile, remove, err := newPlatform("profile.json")
	removeKeys = append(removeKeys, remove)
	if err != nil {
		return nil, cleanup, err
	}
	other, otherProfile, remove, err := newPlatform("other.json")
	removeKeys = append(removeKeys, remove)
	if err != nil {
		return nil, cleanup, err
	}
	catalogue, err := readFromContainer(ctx, django, catalogueFile)
	if err != nil {
		return nil, cleanup, err
	}
	// It answers for the payment provider's hosts too, with nothing on 443,
	// and for the storefront, with its builder catalogue alone.
	if _, err := startAs(profileImage,
		append([]string{"profile", "storefront"}, paymentHosts...),
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader:            bytes.NewReader(catalogue),
			ContainerFilePath: "/srv/api/builder/catalogue",
			FileMode:          0o644,
		}, testcontainers.ContainerFile{
			Reader:            bytes.NewReader(signerProfile),
			ContainerFilePath: "/srv/profile.json",
			FileMode:          0o644,
		}, testcontainers.ContainerFile{
			Reader:            bytes.NewReader(otherProfile),
			ContainerFilePath: "/srv/other.json",
			FileMode:          0o644,
		}),
		testcontainers.WithCmd("httpd", "-f", "-p", stubPort, "-h", "/srv"),
		testcontainers.WithExposedPorts(stubPort+"/tcp"),
		testcontainers.WithWaitStrategyAndDeadline(startupDeadline,
			wait.ForListeningPort(stubPort+"/tcp")),
	); err != nil {
		return nil, cleanup, err
	}

	gateway, err := start(gatewayImage, "gateway",
		testcontainers.WithEnv(map[string]string{
			// Development lets the gateway fetch a profile over plain http.
			"ENV":                        "development",
			"DJANGO_BASE_URL":            "http://backend:8000/api/v1",
			"DJANGO_PUBLIC_HOST":         platformHost,
			"REDIS_URL":                  "redis://redis:6379/" + gatewayRedisDB,
			"INTERNAL_EVENTS_SECRET":     secret,
			"SIGNING_KEY_ENCRYPTION_KEY": randomKEK(),
			"ASSETS_HOST":                "assets.localhost",
			"STAFF_CONNECT_HOST":         connectHost,
			"STOREFRONT_DEFAULT_LOCALE":  "el",
			"TENANT_CACHE_TTL":           tenantCacheTTL.String(),
			// The suite sends every call from one client to one store,
			// so the default per-(host, client) budget runs out late in
			// the run and a test is refused 429 before it is served. The
			// limiter is the integration suite's to test.
			"RATE_LIMIT_PER_MIN": "6000",
			"RATE_LIMIT_BURST":   "1000",
		}),
		testcontainers.WithExposedPorts("8080/tcp"),
		// Ready, not listening: the image has no shell, so a port wait
		// checks only the host's mapped port, which accepts connections
		// before the gateway does, and the first test was reset.
		testcontainers.WithWaitStrategyAndDeadline(startupDeadline,
			wait.ForHTTP("/readyz").WithPort("8080/tcp")),
	)
	if err != nil {
		return nil, cleanup, err
	}
	endpoint, err := gateway.PortEndpoint(ctx, "8080/tcp", "http")
	if err != nil {
		return nil, cleanup, err
	}
	return &stack{
		gatewayURL: endpoint,
		profileURL: signer.profileURL,
		signer:     signer,
		other:      other,
		django:     django,
		gateway:    gateway,
		redis:      redis,
		seeded:     data,
		secret:     secret,
	}, cleanup, nil
}

func containerLogs(
	ctx context.Context, c testcontainers.Container,
) (string, error) {
	r, err := c.Logs(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = r.Close() }()
	var b bytes.Buffer
	if _, err := io.Copy(&b, r); err != nil {
		return "", err
	}
	return b.String(), nil
}

// readFromContainer is the content of a file in c, a path relative to its
// working directory.
func readFromContainer(
	ctx context.Context, c testcontainers.Container, file string,
) ([]byte, error) {
	code, out, err := c.Exec(ctx, []string{"cat", file}, tcexec.Multiplexed())
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	content, err := io.ReadAll(out)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	if code != 0 {
		return nil, fmt.Errorf("read %s exited %d: %s", file, code, content)
	}
	return content, nil
}

func tail(s string) string {
	const keep = 12000
	if len(s) > keep {
		return s[len(s)-keep:]
	}
	return s
}

// shellResult separates Django's logs from the script's one-line result.
func shellResult(out string) (logs, line string, found bool) {
	logs, result, found := strings.CutLast(out, "REALSTACK ")
	line, _, _ = strings.Cut(result, "\n")
	return logs, line, found
}

func parseSeeded(out string) (seeded, error) {
	_, line, found := shellResult(out)
	if !found {
		return seeded{}, fmt.Errorf("seed printed no result:\n%s", tail(out))
	}
	var data seeded
	if err := json.Unmarshal([]byte(line), &data); err != nil {
		return seeded{}, fmt.Errorf("seed result: %w", err)
	}
	return data, nil
}
