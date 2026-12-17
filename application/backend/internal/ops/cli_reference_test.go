package ops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/migrate"
	"github.com/devforth/fiatless/application/backend/internal/ops"
)

var updateOperatorReference = flag.Bool("update", false, "rewrite api/operator.json from the code")

const operatorReferencePath = "../../api/operator.json"

// What the docs site's operator section renders: the CLI as ops.Usage prints it, the api's settings, and numbers.
type operatorReference struct {
	CLI      cliReference   `json:"cli"`
	Settings []setting      `json:"settings"`
	Facts    map[string]int `json:"facts"`
}

type cliReference struct {
	Synopsis string     `json:"synopsis"`
	Groups   []cliGroup `json:"groups"`
}

type cliGroup struct {
	Text     string       `json:"text"`
	Commands []cliCommand `json:"commands"`
}

type cliCommand struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Flags       []cliFlag `json:"flags"`
}

type cliFlag struct {
	Flag    string `json:"flag"`
	Meaning string `json:"meaning"`
}

type setting struct {
	Name    string `json:"name"`
	Default string `json:"default"`
}

func TestOperatorReferenceMatchesTheCode(t *testing.T) {
	cli, err := parseUsage(ops.Usage)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := apiSettings(t)
	if err != nil {
		t.Fatal(err)
	}
	var computed bytes.Buffer
	encoder := json.NewEncoder(&computed)
	// The usage's <uuid> placeholders stay readable in the file.
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(operatorReference{
		CLI:      cli,
		Settings: settings,
		Facts: map[string]int{
			"dynamic_evm_max_networks": config.DynamicEVMMaxNetworks,
			"fail_payout_overdue_h":    int(ops.PayoutOverdueAfter.Hours()),
			"postgres_floor":           postgresFloor(t),
		},
	}); err != nil {
		t.Fatal(err)
	}
	if *updateOperatorReference {
		if err := os.WriteFile(operatorReferencePath, computed.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	committed, err := os.ReadFile(operatorReferencePath)
	if err != nil {
		t.Fatalf("read %s: %v", operatorReferencePath, err)
	}
	if !bytes.Equal(committed, computed.Bytes()) {
		t.Fatal("api/operator.json differs from the code: run go test ./internal/ops -run '^TestOperatorReferenceMatchesTheCode$' -update")
	}
}

// The oldest PostgreSQL major migrate.ServerFloor admits, so the docs name the floor the code holds.
func postgresFloor(t *testing.T) int {
	t.Helper()
	match := regexp.MustCompile(`< (\d+)0000 THEN[\s\S]*PostgreSQL (\d+) or newer`).FindStringSubmatch(migrate.ServerFloor)
	if match == nil || match[1] != match[2] {
		t.Fatalf("migrate.ServerFloor names no one PostgreSQL major:\n%s", migrate.ServerFloor)
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	return major
}

func TestTheUsageParserRefusesALineItCannotPlace(t *testing.T) {
	for name, tc := range map[string]struct{ usage, want string }{
		"text after a command's flags": {"fiatless\n\nGroup:\n\n  a-b  Does a.\n               -x <n>  the n\n               more\n",
			`line 7 of the usage: "               more" fits no place`},
		"a flag outside a command":        {"fiatless\n\nGroup:\n               -x <n>  the n\n", "line 4 of the usage"},
		"a command outside a group":       {"fiatless\n\n  a-b  Does a.\n", "line 3 of the usage"},
		"a command without a description": {"fiatless\n\nGroup:\n\n  a-b\n\n", "a-b has no description"},
		"a flag without a meaning":        {"fiatless\n\nGroup:\n\n  a-b  Does a.\n               -x <n>\n", "a-b -x <n> has no meaning"},
	} {
		if _, err := parseUsage(tc.usage); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want one containing %q", name, err, tc.want)
		}
	}
}

var (
	usageCommand = regexp.MustCompile(`^  ([a-z][a-z0-9-]*)(?: +(\S.*))?$`)
	usageFlag    = regexp.MustCompile(`^ {15}(-\S.*?)(?: {2,}(\S.*))?$`)
	usageText    = regexp.MustCompile(`^ {15}(\S.*)$`)
	usageMeaning = regexp.MustCompile(`^ {36}(\S.*)$`)
)

// The usage's own layout: a group's text at column 0, a command at 2, its text and flags at 15, a flag's text at 36.
func parseUsage(usage string) (cliReference, error) {
	lines := strings.Split(strings.TrimRight(usage, "\n"), "\n")
	ref := cliReference{Synopsis: lines[0], Groups: []cliGroup{}}
	join := func(to *string, text string) { *to = strings.TrimSpace(*to + " " + text) }
	inText, inCommand := false, false
	for index, line := range lines[1:] {
		var group *cliGroup
		if len(ref.Groups) > 0 {
			group = &ref.Groups[len(ref.Groups)-1]
		}
		var command *cliCommand
		if inCommand {
			command = &group.Commands[len(group.Commands)-1]
		}
		switch m := usageCommand.FindStringSubmatch(line); {
		case line == "":
			inText, inCommand = false, false
		case line[0] != ' ' && !inCommand:
			if !inText {
				ref.Groups = append(ref.Groups, cliGroup{Commands: []cliCommand{}})
				group = &ref.Groups[len(ref.Groups)-1]
			}
			join(&group.Text, line)
			inText = true
		case m != nil && group != nil && !inText:
			group.Commands = append(group.Commands, cliCommand{Name: m[1], Description: m[2], Flags: []cliFlag{}})
			inCommand = true
		case command != nil && usageFlag.MatchString(line):
			f := usageFlag.FindStringSubmatch(line)
			command.Flags = append(command.Flags, cliFlag{Flag: f[1], Meaning: f[2]})
		case command != nil && len(command.Flags) == 0 && usageText.MatchString(line):
			join(&command.Description, usageText.FindStringSubmatch(line)[1])
		case command != nil && len(command.Flags) > 0 && usageMeaning.MatchString(line):
			join(&command.Flags[len(command.Flags)-1].Meaning, usageMeaning.FindStringSubmatch(line)[1])
		default:
			return cliReference{}, fmt.Errorf("line %d of the usage: %q fits no place in its layout", index+2, line)
		}
	}
	for _, group := range ref.Groups {
		for _, command := range group.Commands {
			if command.Description == "" {
				return cliReference{}, fmt.Errorf("%s has no description in the usage", command.Name)
			}
			for _, f := range command.Flags {
				if f.Meaning == "" {
					return cliReference{}, fmt.Errorf("%s %s has no meaning in the usage", command.Name, f.Flag)
				}
			}
		}
	}
	return ref, nil
}

// Every setting the api reads through config.ReadSettings, with the value it takes when unset.
func apiSettings(t *testing.T) ([]setting, error) {
	targets := []any{&config.Config{}, &bitcoinruntime.Config{}}
	for _, chain := range chains.All() {
		targets = append(targets, chain.Config())
	}
	fields := map[reflect.Type]map[string][]int{}
	for _, target := range targets {
		kind := reflect.TypeOf(target).Elem()
		walked := map[string][]int{}
		walkSettings(kind, "", nil, walked)
		// The library's own traversal decides what is read; the walk only maps each name to its field.
		read := map[string]bool{}
		recorder := envconfig.LookuperFunc(func(key string) (string, bool) {
			if key != "" {
				read[key] = true
			}
			return "", false
		})
		if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
			Target: reflect.New(kind).Interface(), Lookuper: recorder,
		}); err != nil {
			return nil, fmt.Errorf("read %s's settings: %w", kind, err)
		}
		if got, want := slices.Sorted(maps.Keys(read)), slices.Sorted(maps.Keys(walked)); !slices.Equal(got, want) {
			return nil, fmt.Errorf("%s: the library reads %v, the walk found %v", kind, got, want)
		}
		fields[kind] = walked
	}
	// ReadSettings itself on an environment where none is set: it turns some unset switches on. MODE is unset too, so
	// a default that still differs by mode is testnet's until mode parity removes the difference.
	for _, walked := range fields {
		for name := range walked {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				return nil, err
			}
		}
	}
	defaults := map[string]string{}
	for kind, walked := range fields {
		fresh := reflect.New(kind)
		if err := config.ReadSettings(context.Background(), fresh.Interface()); err != nil {
			return nil, fmt.Errorf("read %s's settings unset: %w", kind, err)
		}
		for name, index := range walked {
			field, err := fresh.Elem().FieldByIndexErr(index)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			value := settingText(field)
			if old, seen := defaults[name]; seen && old != value {
				return nil, fmt.Errorf("%s defaults to both %q and %q", name, old, value)
			}
			defaults[name] = value
		}
	}
	settings := []setting{}
	for _, name := range slices.Sorted(maps.Keys(defaults)) {
		settings = append(settings, setting{Name: name, Default: defaults[name]})
	}
	return settings, nil
}

func walkSettings(t reflect.Type, prefix string, at []int, out map[string][]int) {
	for i := range t.NumField() {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		index := append(slices.Clone(at), i)
		name, options, _ := strings.Cut(field.Tag.Get("env"), ",")
		inner := ""
		for option := range strings.SplitSeq(options, ",") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(option), "prefix="); ok {
				inner = rest
			}
		}
		if name = strings.TrimSpace(name); name != "" {
			out[prefix+name] = index
		} else if field.Type.Kind() == reflect.Struct {
			walkSettings(field.Type, prefix+inner, index, out)
		}
	}
}

func settingText(value reflect.Value) string {
	for value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return ""
		}
		value = value.Elem()
	}
	if duration, ok := reflect.TypeAssert[time.Duration](value); ok {
		return duration.String()
	}
	switch value.Kind() {
	case reflect.Bool:
		return strconv.FormatBool(value.Bool())
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(value.Float(), 'f', -1, 64)
	}
	return fmt.Sprint(value.Interface())
}
