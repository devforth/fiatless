package schemarules

import (
	"encoding/json"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The assistant's daily cap on a real schema, as the console's role: an asker one question short of it sends ten at
// once through the console's own gate, and exactly one is admitted and recorded.
func TestTheAssistantCapAdmitsOneOfTenQuestionsSentAtOnce(t *testing.T) {
	consoleNodeBin(t)
	db := testutil.NewPostgresDB(t)
	var result struct {
		Cap     int    `json:"cap"`
		Asker   string `json:"asker"`
		Answers []struct {
			Allowed bool   `json:"allowed"`
			Error   string `json:"error"`
		} `json:"answers"`
	}
	if err := json.Unmarshal([]byte(runConsoleScript(t, db, "assistantCap.e2e.ts", "ASSISTANT_CAP_RESULT")), &result); err != nil {
		t.Fatal(err)
	}
	if result.Cap != 100 || len(result.Answers) != 10 {
		t.Fatalf("cap %d with %d answers, want 100 and 10", result.Cap, len(result.Answers))
	}
	admitted := 0
	for _, answer := range result.Answers {
		if answer.Allowed {
			admitted++
		} else if answer.Error != "The assistant allows 100 questions a day." {
			t.Errorf("a question was refused for another reason: %q", answer.Error)
		}
	}
	var recorded int64
	if err := db.Raw(`SELECT count(*) FROM audit_events WHERE actor_id = ? AND action = 'admin_console.assistant.ask'`,
		result.Asker).Scan(&recorded).Error; err != nil {
		t.Fatal(err)
	}
	if admitted != 1 || recorded != int64(result.Cap) {
		t.Errorf("%d of 10 questions admitted and %d recorded, want 1 and %d", admitted, recorded, result.Cap)
	}
}
