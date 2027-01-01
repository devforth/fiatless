package schemarules

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

var (
	docsSQL         = regexp.MustCompile("(?s)\n *```sql\n(.*?)\n *```")
	docsReads       = regexp.MustCompile(`^(?:\s*--[^\n]*\n)*\s*(?:SELECT|WITH)\b`)
	docsPlaceholder = regexp.MustCompile(`<[^<>\n]+>`)
)

// operate/alerts/index.md, "Who runs the queries": a role that holds only SELECT runs each block that reads, or the
// schema owner where the text just above it says so.
func TestEveryDocsQueryRunsAsTheRoleItsPageNames(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	// In this database alone the console's role becomes that reader.
	for _, change := range []string{"REVOKE ALL ON ALL FUNCTIONS IN SCHEMA public FROM ",
		"REVOKE ALL ON ALL TABLES IN SCHEMA public FROM ", "GRANT SELECT ON ALL TABLES IN SCHEMA public TO "} {
		testutil.MustExec(t, owner, change+testutil.PostgresAdminRole)
	}
	read := 0
	testutil.WithPostgresRole(t, owner, testutil.PostgresAdminRole, func(reader *gorm.DB) {
		err := filepath.WalkDir("../../../frontend/docs-site/operate", func(path string, _ fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, ".md") {
				return err
			}
			page, err := os.ReadFile(path)
			for _, at := range docsSQL.FindAllSubmatchIndex(page, -1) {
				query, above, role := string(page[at[2]:at[3]]), strings.TrimSpace(string(page[:at[0]])), reader
				if !docsReads.MatchString(query) {
					continue
				}
				read++
				if strings.Contains(above[strings.LastIndex(above, "\n\n")+1:], "schema owner") {
					role = owner
				}
				query = docsPlaceholder.ReplaceAllString(query, "00000000-0000-0000-0000-000000000000")
				if err := role.Exec(query).Error; err != nil {
					t.Errorf("%s: %v\n%s", path, err, query)
				}
			}
			return err
		})
		if err != nil || read < 40 {
			t.Fatalf("ran %d queries (%v), want the 40 and more of the operator's pages", read, err)
		}
	})
}
