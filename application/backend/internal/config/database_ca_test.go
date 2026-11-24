package config

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"fiatless/internal/db"
	"fiatless/internal/testutil"
)

type privateCAPostgres struct {
	host, port, password string
	// Where another container reaches it, on port 5432; its certificate names this address too.
	bridgeIP string
	// PEM files on the host: the CA that signed the server's certificate, and one that did not.
	caFile, otherCAFile string
}

// A managed PostgreSQL (RDS, Cloud SQL, DigitalOcean) whose certificate a private CA signed.
func startPrivateCAPostgres(t *testing.T) privateCAPostgres {
	t.Helper()
	testutil.NeedsPostgres(t)
	const password = "private-ca-test-password"
	ctx := context.Background()
	container, err := tcpostgres.Run(ctx, testutil.PostgresImage,
		tcpostgres.WithDatabase("fiatless"), tcpostgres.WithUsername(runtimeDatabaseRole),
		tcpostgres.WithPassword(password),
		testcontainers.WithTmpfs(map[string]string{"/var/lib/postgresql": "rw"}),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	bridgeIP, err := container.ContainerIP(ctx)
	if err != nil || bridgeIP == "" {
		t.Fatalf("the database's address on its network: %q, %v", bridgeIP, err)
	}

	dir := t.TempDir()
	caKey, caCert := newTestCA(t, "Fiatless test private CA")
	serverCert, serverKey := newServerCertificate(t, caKey, caCert, host, bridgeIP)
	_, otherCA := newTestCA(t, "Some other private CA")
	pg := privateCAPostgres{host: host, port: port.Port(), password: password, bridgeIP: bridgeIP,
		caFile: filepath.Join(dir, "ca.pem"), otherCAFile: filepath.Join(dir, "other-ca.pem")}
	writePEM(t, pg.caFile, "CERTIFICATE", caCert.Raw)
	writePEM(t, pg.otherCAFile, "CERTIFICATE", otherCA.Raw)

	for path, body := range map[string][]byte{
		"/tmp/server.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverCert}),
		"/tmp/server.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: serverKey}),
	} {
		if err := container.CopyToContainer(ctx, body, path, 0o600); err != nil {
			t.Fatalf("copy %s: %v", path, err)
		}
	}
	// PostgreSQL reads its key only when the server's own user owns it.
	if code, _, err := container.Exec(ctx, []string{"chown", "postgres:postgres", "/tmp/server.crt", "/tmp/server.key"}); err != nil || code != 0 {
		t.Fatalf("chown the server certificate: exit %d, %v", code, err)
	}
	// TLS goes on by reload.
	plain, err := pgx.Connect(ctx, "host="+host+" port="+pg.port+" user="+runtimeDatabaseRole+
		" password="+password+" dbname=fiatless sslmode=disable")
	if err != nil {
		t.Fatalf("connect to configure TLS: %v", err)
	}
	defer plain.Close(ctx)
	for _, statement := range []string{
		"CREATE ROLE fiatless_admin LOGIN PASSWORD '" + password + "'",
		"CREATE ROLE fiatless_schema_owner LOGIN PASSWORD '" + password + "'",
		"GRANT CREATE ON SCHEMA public TO fiatless_schema_owner",
		"ALTER SYSTEM SET ssl_cert_file = '/tmp/server.crt'",
		"ALTER SYSTEM SET ssl_key_file = '/tmp/server.key'",
		"ALTER SYSTEM SET ssl = on",
		"SELECT pg_reload_conf()",
	} {
		if _, err := plain.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	// The postmaster reloads after the call returns: wait until it serves TLS.
	for attempt := 0; ; attempt++ {
		conn, err := pgx.Connect(ctx, "host="+host+" port="+pg.port+" user="+runtimeDatabaseRole+
			" password="+password+" dbname=fiatless sslmode=require")
		if err == nil {
			_ = conn.Close(ctx)
			break
		}
		if attempt == 100 {
			t.Fatalf("the server never served TLS: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return pg
}

func newTestCA(t *testing.T, name string) (*ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, cert
}

func newServerCertificate(t *testing.T, caKey *ecdsa.PrivateKey, ca *x509.Certificate, hosts ...string) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: hosts[0]},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return der, keyDER
}

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The api's own path: DATABASE_ settings into the connection string pgx (and gorm through it) parses.
func connectAsTheApi(t *testing.T, database DatabaseConfig) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, database.ConnectionString())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var encrypted bool
	if err := conn.QueryRow(ctx, "SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()").Scan(&encrypted); err != nil {
		return err
	}
	if !encrypted {
		t.Fatal("the api's connection is not TLS")
	}
	return nil
}

// The console's own connector (node-postgres) under tsx; FIATLESS_CONSOLE_NODE_BIN names a Node 24 bin directory.
func TestTheConsoleTrustsADatabaseCAOnlyWhenItIsNamed(t *testing.T) {
	nodeBin := os.Getenv("FIATLESS_CONSOLE_NODE_BIN")
	if nodeBin == "" {
		t.Skip("FIATLESS_CONSOLE_NODE_BIN is not set")
	}
	pg := startPrivateCAPostgres(t)
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	console, err := filepath.Abs(filepath.Join("..", "..", "..", "frontend", "admin-app"))
	if err != nil {
		t.Fatal(err)
	}
	connect := func(query string) string {
		t.Helper()
		databaseURL := (&url.URL{Scheme: "postgresql", User: url.UserPassword("fiatless_admin", pg.password),
			Host: net.JoinHostPort(pg.host, pg.port), Path: "/fiatless", RawQuery: query}).String()
		command := exec.Command(filepath.Join(console, "node_modules", ".bin", "tsx"), "databaseCa.e2e.ts")
		command.Dir = console
		command.Env = append(os.Environ(), "PATH="+nodeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"CONSOLE_DATABASE_URL="+databaseURL, "ADMINFORTH_SECRET="+hex.EncodeToString(secret))
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("databaseCa.e2e.ts: %v\n%s", err, output)
		}
		for _, line := range strings.Split(string(output), "\n") {
			if result, ok := strings.CutPrefix(line, "DATABASE_CA_RESULT "); ok {
				t.Logf("%s: %s", query, result)
				return result
			}
		}
		t.Fatalf("databaseCa.e2e.ts printed no result:\n%s", output)
		return ""
	}
	// The console's startup check names the setting; AdminForth's own refusal names none.
	const named = "add its CA bundle to DATABASE_URL as sslrootcert=<path>"
	if got := connect("sslmode=verify-full"); !strings.HasPrefix(got, "refused ") || !strings.Contains(got, named) {
		t.Fatalf("the console with Node's own trust store: %s, want refused naming sslrootcert", got)
	}
	if got := connect("sslmode=verify-full&sslrootcert=" + url.QueryEscape(pg.otherCAFile)); !strings.HasPrefix(got, "refused ") ||
		!strings.Contains(got, named) {
		t.Fatalf("the console trusting another CA: %s, want refused naming sslrootcert", got)
	}
	if got := connect("sslmode=verify-full&sslrootcert=" + url.QueryEscape(pg.caFile)); got != "connected ssl=true" {
		t.Fatalf("the console trusting the database's CA: %s, want connected over TLS", got)
	}
}

func TestTheApiTrustsADatabaseCAOnlyWhenItIsNamed(t *testing.T) {
	pg := startPrivateCAPostgres(t)
	settings := map[string]string{"DATABASE_HOST": pg.host, "DATABASE_PORT": pg.port, "DATABASE_PASSWORD": pg.password}
	database := loadConfigFromMap(t, settings).Database
	err := connectAsTheApi(t, database)
	if err == nil || !strings.Contains(err.Error(), "certificate signed by unknown authority") {
		t.Fatalf("verify-full against a private CA with the image's trust store: %v, want unknown authority", err)
	}
	// The api's own connect names the setting at once: no retry clears it.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := db.Connect(ctx, database.ConnectionString()); err == nil ||
		!strings.Contains(err.Error(), "name its CA bundle in DATABASE_SSLROOTCERT") {
		t.Fatalf("the api's connect without the CA: %v, want DATABASE_SSLROOTCERT named", err)
	} else {
		t.Logf("refused as the operator sees it: %v", err)
	}

	settings["DATABASE_SSLROOTCERT"] = pg.otherCAFile
	database = loadConfigFromMap(t, settings).Database
	if err := connectAsTheApi(t, database); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Fatalf("trusting another CA: %v, want unknown authority", err)
	}

	settings["DATABASE_SSLROOTCERT"] = pg.caFile
	database = loadConfigFromMap(t, settings).Database
	if err := database.Validate(); err != nil {
		t.Fatalf("the api refuses the CA setting: %v", err)
	}
	if err := connectAsTheApi(t, database); err != nil {
		t.Fatalf("trusting the database's CA: %v", err)
	}
	handle, err := db.Connect(ctx, database.ConnectionString())
	if err != nil {
		t.Fatalf("the api's own connect with the database's CA: %v", err)
	}
	if sqlDB, err := handle.DB(); err == nil {
		_ = sqlDB.Close()
	}

	database.Password = "not-" + pg.password
	if _, err := db.Connect(ctx, database.ConnectionString()); err == nil ||
		!strings.Contains(err.Error(), "correct DATABASE_PASSWORD") || strings.Contains(err.Error(), database.Password) {
		t.Fatalf("the api's connect with a wrong password: %v, want DATABASE_PASSWORD named without the password", err)
	}
}

// Each refusal names the setting at fault, never the password.
func TestAnUnusableDatabaseCAIsNamedWithoutThePassword(t *testing.T) {
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := DatabaseConfig{Host: "db.example.internal", User: runtimeDatabaseRole, Password: "hunter2",
		Name: "fiatless", Port: "5432", SSLMode: "verify-full", TimeZone: "UTC"}
	for _, tc := range []struct {
		name, rootCert, dsn, want string
	}{
		{name: "missing", rootCert: filepath.Join(dir, "absent.pem"), want: "DATABASE_SSLROOTCERT names a file the api cannot read (no such file or directory)"},
		{name: "a directory", rootCert: dir, want: "DATABASE_SSLROOTCERT names a file the api cannot read (is a directory)"},
		{name: "not PEM", rootCert: notPEM, want: "DATABASE_SSLROOTCERT names a file that holds no PEM certificate"},
		{name: "beside a DSN", rootCert: notPEM, dsn: "postgres://fiatless_runtime:hunter2@db/fiatless?sslmode=verify-full",
			want: "DATABASE_SSLROOTCERT is not read while DATABASE_DSN is set"},
		{name: "in the DSN", dsn: "postgres://fiatless_runtime:hunter2@db/fiatless?sslmode=verify-full&sslrootcert=" +
			url.QueryEscape(filepath.Join(dir, "absent.pem")),
			want: "DATABASE_DSN names a TLS file (sslrootcert, sslcert or sslkey) the api cannot read (no such file or directory)"},
	} {
		database := base
		database.SSLRootCert, database.DSN = tc.rootCert, tc.dsn
		err := database.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v, want %q without the password", tc.name, err, tc.want)
		}
	}
}

// The version scripts/migrations/prove-reversible.sh and the demo stack pin.
const migrateImage = "migrate/migrate:v4.19.1"

// The reference's migration DSN holds no password: the job reads it, and a private CA's bundle, from its secrets
// directory, so docker inspect shows neither.
func TestTheMigrateJobTakesItsPasswordAndDatabaseCAFromItsSecretsDirectory(t *testing.T) {
	reference, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "production", "production.env.reference"))
	if err != nil {
		t.Fatal(err)
	}
	documented := regexp.MustCompile(`(?m)^#\s+(pgx5://fiatless_schema_owner@<host>:5432/\S+)$`).FindSubmatch(reference)
	passLine := regexp.MustCompile(`holding one line,\s+#\s+(\S+:<password>)`).FindSubmatch(reference)
	caDir := regexp.MustCompile(`&sslrootcert=(/run/secrets/fiatless_migrate/)<file>`).FindSubmatch(reference)
	if documented == nil || passLine == nil || caDir == nil {
		t.Fatal("production.env.reference no longer shows the migration DSN, its pgpass line and its CA parameter")
	}
	passfile := regexp.MustCompile(`[?&]passfile=([^&]+)`).FindSubmatch(documented[1])
	if passfile == nil || !strings.HasPrefix(string(passfile[1]), string(caDir[1])) {
		t.Fatalf("the documented migration DSN %s names no passfile in the job's secrets directory", documented[1])
	}
	pg := startPrivateCAPostgres(t)
	dsn := strings.Replace(string(documented[1]), "<host>", pg.bridgeIP, 1)
	caFile := string(caDir[1]) + "database-ca.pem"

	run := func(database string) (int, string, string) {
		t.Helper()
		ctx := context.Background()
		job, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true,
			ContainerRequest: testcontainers.ContainerRequest{
				Image: migrateImage,
				Cmd:   []string{"-path=/migrations", "-database=" + database, "up"},
				Files: []testcontainers.ContainerFile{
					{HostFilePath: pg.caFile, ContainerFilePath: caFile, FileMode: 0o444},
					{Reader: strings.NewReader(strings.Replace(string(passLine[1]), "<password>", pg.password, 1) + "\n"),
						ContainerFilePath: string(passfile[1]), FileMode: 0o400},
					{Reader: strings.NewReader("CREATE TABLE probe (id int);\n"),
						ContainerFilePath: "/migrations/1_probe.up.sql", FileMode: 0o444},
					{Reader: strings.NewReader("DROP TABLE probe;\n"),
						ContainerFilePath: "/migrations/1_probe.down.sql", FileMode: 0o444},
				},
				WaitingFor: wait.ForExit().WithExitTimeout(60 * time.Second),
			}})
		if err != nil {
			t.Fatalf("run %s: %v", migrateImage, err)
		}
		defer func() { _ = job.Terminate(context.Background()) }()
		state, err := job.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		inspected, err := job.Inspect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		shown, err := json.Marshal(inspected)
		if err != nil {
			t.Fatal(err)
		}
		logs, err := job.Logs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer logs.Close()
		out, err := io.ReadAll(logs)
		if err != nil {
			t.Fatal(err)
		}
		return state.ExitCode, string(out), string(shown)
	}

	if code, out, _ := run(dsn); code == 0 || !strings.Contains(out, "certificate signed by unknown authority") {
		t.Fatalf("the documented DSN without the CA: exit %d, %s; want verify-full to refuse the database", code, out)
	}
	code, out, shown := run(dsn + "&sslrootcert=" + caFile)
	if code != 0 || !strings.Contains(out, "1/u probe") {
		t.Fatalf("the documented DSN with the CA: exit %d, %s; want the migration applied", code, out)
	}
	if strings.Contains(shown, pg.password) || strings.Contains(out, pg.password) {
		t.Fatal("docker inspect or the job's output shows the schema owner's password")
	}
}
