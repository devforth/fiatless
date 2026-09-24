package testutil

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// A session that records every statement it runs, parameters inlined, so a test can EXPLAIN what the code sent.
func CaptureSQL(db *gorm.DB) (*gorm.DB, *[]string) {
	statements := &[]string{}
	return db.Session(&gorm.Session{Logger: sqlCapture{Interface: db.Logger, statements: statements}}), statements
}

type sqlCapture struct {
	gormlogger.Interface
	statements *[]string
}

func (c sqlCapture) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return sqlCapture{Interface: c.Interface.LogMode(level), statements: c.statements}
}

func (c sqlCapture) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	statement, _ := fc()
	*c.statements = append(*c.statements, statement)
	c.Interface.Trace(ctx, begin, fc, err)
}

type PlanNode struct {
	NodeType     string     `json:"Node Type"`
	RelationName string     `json:"Relation Name"`
	IndexName    string     `json:"Index Name"`
	Plans        []PlanNode `json:"Plans"`
}

// Every node of the statement's plan, subplans included, depth first.
func PlanNodes(t testing.TB, db *gorm.DB, statement string) []PlanNode {
	t.Helper()
	var raw string
	if err := db.Raw("EXPLAIN (FORMAT JSON) " + statement).Row().Scan(&raw); err != nil {
		t.Fatalf("explain: %v\n%s", err, statement)
	}
	var plans []struct {
		Plan PlanNode `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("decode the plan: %v\n%s", err, raw)
	}
	var nodes []PlanNode
	var walk func(PlanNode)
	walk = func(node PlanNode) {
		nodes = append(nodes, node)
		for _, child := range node.Plans {
			walk(child)
		}
	}
	walk(plans[0].Plan)
	return nodes
}
