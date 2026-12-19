// Command logrkinds logs one key per Go type through logr with the zapr
// sink and zap's production JSON encoder. logclash's tests compare its
// predicted JSON kind for each key with the kind in this real output.
package main

import (
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type Code uint32

func (c Code) String() string { return "Unavailable" }

type ID int

type Level int

func (l Level) MarshalText() ([]byte, error) { return []byte("high"), nil }

type Point struct{ X, Y int }

type obj struct{}

func (obj) MarshalLogObject(enc zapcore.ObjectEncoder) error { enc.AddInt("n", 1); return nil }

type myErr struct{}

func (myErr) Error() string { return "e" }

type marshaler struct{}

func (marshaler) MarshalLog() any { return "marshaled" }

func main() {
	cfg := zap.NewProductionEncoderConfig()
	cfg.TimeKey = ""
	zlog := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(cfg), zapcore.AddSync(os.Stdout), zap.DebugLevel))
	var log logr.Logger = zapr.NewLogger(zlog)

	var err error = errors.New("boom")
	n := 3
	log.Info("kinds",
		"k_str", "s",
		"k_int", 1,
		"k_float", 1.5,
		"k_bool", true,
		"k_code", Code(3),
		"k_id", ID(3),
		"k_level", Level(1),
		"k_point", Point{1, 2},
		"k_err", err,
		"k_myerr", myErr{},
		"k_bytes", []byte("hi"),
		"k_dur", time.Second,
		"k_time", time.Unix(1, 0),
		"k_jsonnum", json.Number("12"),
		"k_map", map[string]int{"a": 1},
		"k_obj", obj{},
		"k_ints", []int{1},
		"k_intp", &n,
		"k_iface", any("s"),
		"k_marshaler", marshaler{},
	)
	log.WithValues("wv_str", "x", "wv_num", 42).V(1).Info("with values")
	log.Error(err, "failed", "e_code", Code(1), "e_bool", false)
}
