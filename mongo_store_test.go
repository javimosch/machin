package main

import (
	"os"
	"strings"
	"testing"
)

// Live checks for the store-grade Mongo helpers (mupdate/mindex/mfindx/mserver/errors).
// Gated: needs a THROWAWAY MongoDB (the program creates and drops db machin_store_live).
//
//	MACHIN_MONGO_TEST=1 [MACHIN_MONGO_HOST=..] [MACHIN_MONGO_PORT=..] \
//	  [MACHIN_MONGO_USER=.. MACHIN_MONGO_PASS=..] [MACHIN_MONGO_WIRE_MIN=8] go test -run TestMongoStore
//
// The same program (framework/tests/mongo_store_live.src) can be built standalone and run
// next to a server; see its header. Pure command-construction tests are in
// framework/tests/mongo_test.src (`make mfl-test`).
func TestMongoStore(t *testing.T) {
	if os.Getenv("MACHIN_MONGO_TEST") == "" {
		t.Skip("set MACHIN_MONGO_TEST=1 (and run a throwaway MongoDB) to run the store checks")
	}
	for from, to := range map[string]string{
		"MACHIN_MONGO_HOST": "MONGO_HOST", "MACHIN_MONGO_PORT": "MONGO_PORT",
		"MACHIN_MONGO_USER": "MONGO_USER", "MACHIN_MONGO_PASS": "MONGO_PASS",
		"MACHIN_MONGO_WIRE_MIN": "MONGO_WIRE_MIN",
	} {
		if v := os.Getenv(from); v != "" {
			t.Setenv(to, v)
		}
	}
	var src strings.Builder
	for _, f := range []string{"framework/bson.src", "framework/mongo.src", "framework/tests/mongo_store_live.src"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("MACHIN_MONGO_TEST is set but %s cannot be read: %v", f, err)
		}
		src.Write(b)
		src.WriteString("\n")
	}
	out, err := RunCaptured(progFromSrcMust(t, src.String()))
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	t.Log("\n" + out)
	if strings.Contains(out, "FAIL ") || !strings.Contains(out, "failures=0") {
		t.Fatalf("store checks failed:\n%s", out)
	}
}
