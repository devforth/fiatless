package app_test

import (
	"context"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/server"
)

// A key pasted into the wrong setting by mistake.
const pastedKey = "ZZ25PASTEDKEY0123456789abcdefXYZ"

// A key of digits alone, short enough to parse as an int64: it passes a numeric setting's parse.
const pastedDigits = "2525839104729384710"

// Every typed chain setting is read by the function composition reads it with: a value that is not of its type is
// refused by the setting's own name and form, never quoted.
func TestATypedSettingIsRefusedByItsNameNeverItsValue(t *testing.T) {
	typed := 0
	for _, setting := range chainSettings(t) {
		if setting.kind == reflect.String {
			continue
		}
		typed++
		t.Run(setting.name, func(t *testing.T) {
			t.Setenv(setting.name, pastedKey)
			for _, chain := range chains.All() {
				err := config.ReadSettings(context.Background(), chain.Config())
				if !setting.readBy[chain.Name()] {
					if err != nil {
						t.Fatalf("%s does not read %s, yet refused: %v", chain.Name(), setting.name, err)
					}
					continue
				}
				if err == nil || !strings.HasPrefix(err.Error(), setting.name+" is not ") || shows(err.Error()) {
					t.Fatalf("%s read %s=%s as %v, want a refusal naming the setting and its form only",
						chain.Name(), setting.name, pastedKey, err)
				}
			}
		})
	}
	if typed < 25 {
		t.Fatalf("the walk found %d typed settings; it no longer reads the chains' configuration", typed)
	}
}

// A key pasted into any free-text chain setting of a launched mainnet process, or into a typed one (one stands for
// all above): the unauthenticated /readyz and the process log never show it, and every refusal it causes names the
// setting itself and the next step.
func TestAValuePastedIntoAnySettingIsNamedButNeverShown(t *testing.T) {
	launched, _, _ := app.ComposeMainnetHoldingSeeds(t, app.LeakCheckSeed, app.LeakCheckPassphrase, true)
	if len(launched.Chains) != 2 {
		t.Fatalf("the launched world composed %d chains, want EVM and Tron: %v", len(launched.Chains),
			launched.ChainFailures)
	}
	before := map[string]bool{}
	for _, failure := range launched.ChainFailures {
		before[failure.Chain+": "+failure.Err.Error()] = true
	}
	for _, setting := range chainSettings(t) {
		pasted := map[string]string{}
		if setting.kind == reflect.String || setting.name == "TRON_RPS" {
			pasted["key"] = pastedKey
		}
		if setting.decimal {
			pasted["digits"] = pastedDigits
		}
		for form, value := range pasted {
			t.Run(setting.name+"/"+form, func(t *testing.T) {
				t.Setenv(setting.name, value)
				application, processLog := app.RestartMainnet(t)
				response := httptest.NewRecorder()
				server.NewRouter(application).ServeHTTP(response, readyz(app.LeakCheckAPIKey))
				for label, text := range map[string]string{"/readyz": response.Body.String(), "the log": processLog()} {
					if shows(text) {
						t.Errorf("%s shows the value pasted into %s: %s", label, setting.name, text)
					}
				}
				named := false
				for _, failure := range application.ChainFailures {
					text := failure.Err.Error()
					// EVM's summary defers to each network's own refusal, checked here as a failure of its own.
					if before[failure.Chain+": "+text] || strings.Contains(text, "each one left out is reported with its reason") {
						continue
					}
					named = true
					if !strings.Contains(text, setting.name) || !strings.Contains(text, "recreate the api") {
						t.Errorf("%s left out %s with %q, which names neither %s nor the next step", setting.name,
							failure.Chain, text, setting.name)
					}
				}
				if form == "key" && setting.name == "TRON_RPS" && !named {
					t.Errorf("TRON_RPS=%s composed Tron anyway: %v", pastedKey, application.ChainFailures)
				}
			})
		}
	}
}

var plainDecimal = regexp.MustCompile(`^[0-9]+$`)

func shows(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "zz25") || strings.Contains(lower, "456789abcdef") || strings.Contains(text, pastedDigits)
}

type chainSetting struct {
	name string
	kind reflect.Kind
	// Digits pass its parse: a number, or a string its default or the launched world writes in decimal.
	decimal bool
	// The chains whose configuration holds it.
	readBy map[string]bool
}

// Every env setting a chain reads, through nested prefixes, once each.
func chainSettings(t *testing.T) []chainSetting {
	t.Helper()
	index := map[string]int{}
	var settings []chainSetting
	var walk func(chain string, typ reflect.Type, prefix string)
	walk = func(chain string, typ reflect.Type, prefix string) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		for i := range typ.NumField() {
			field := typ.Field(i)
			tag, tagged := field.Tag.Lookup("env")
			key, options, _ := strings.Cut(tag, ",")
			fieldType := field.Type
			for fieldType.Kind() == reflect.Pointer {
				fieldType = fieldType.Elem()
			}
			if fieldType.Kind() == reflect.Struct && fieldType.PkgPath() != "time" {
				nested := prefix
				for _, option := range strings.Split(options, ",") {
					if value, ok := strings.CutPrefix(strings.TrimSpace(option), "prefix="); ok {
						nested += value
					}
				}
				walk(chain, fieldType, nested)
				continue
			}
			name := prefix + strings.TrimSpace(key)
			if !tagged || strings.TrimSpace(key) == "" {
				continue
			}
			if _, seen := index[name]; !seen {
				index[name] = len(settings)
				_, written, _ := strings.Cut(options, "default=")
				kind := fieldType.Kind()
				settings = append(settings, chainSetting{name: name, kind: kind, readBy: map[string]bool{},
					decimal: kind >= reflect.Int && kind <= reflect.Float64 && fieldType.PkgPath() != "time" ||
						kind == reflect.String && (plainDecimal.MatchString(strings.TrimSpace(written)) ||
							plainDecimal.MatchString(os.Getenv(name)))})
			}
			settings[index[name]].readBy[chain] = true
		}
	}
	for _, chain := range chains.All() {
		walk(chain.Name(), reflect.TypeOf(chain.Config()), "")
	}
	if _, ok := index["TRON_CANONICAL_MAX_REORG_DEPTH"]; !ok {
		t.Fatalf("the walk missed a prefixed setting: %v", settings)
	}
	return settings
}
