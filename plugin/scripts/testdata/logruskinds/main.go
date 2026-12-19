// Command logruskinds logs one key per Go type through logrus's
// JSONFormatter using WithField, WithFields and WithError. logclash's tests
// compare its predicted JSON kind for each key with the kind in this real
// output.
package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"time"

	"github.com/sirupsen/logrus"
)

type Status int

func (s Status) String() string { return "paid" }

type Level int

func (l Level) MarshalText() ([]byte, error) { return []byte("high"), nil }

type PtrText int

func (p *PtrText) MarshalText() ([]byte, error) { return []byte("ptr"), nil }

type Raw struct{}

func (Raw) MarshalJSON() ([]byte, error) { return []byte(`"raw"`), nil }

type Name string
type ID int64
type Point struct{ X, Y int }

type myErr struct{ Code int }

func (e myErr) Error() string { return "my error" }

func main() {
	log := logrus.New()
	log.SetOutput(os.Stdout)
	log.SetFormatter(&logrus.JSONFormatter{})

	logrus.SetOutput(os.Stdout)
	logrus.SetFormatter(&logrus.JSONFormatter{})

	var err error = errors.New("boom")
	var nilPtr *int
	n := 3
	u, _ := url.Parse("https://example.com/a")
	pt := PtrText(1)
	now := time.Unix(0, 0).UTC()

	log.WithFields(logrus.Fields{
		"str":        "s",
		"int":        1,
		"uint8":      uint8(2),
		"float":      1.5,
		"bool":       true,
		"dur":        time.Second,
		"when":       now,
		"whenp":      &now,
		"err":        err,
		"myerr":      myErr{1},
		"status":     Status(1),
		"lvl":        Level(2),
		"ptrtext":    &pt,
		"ptrtextval": pt,
		"raw":        Raw{},
		"name":       Name("n"),
		"id":         ID(4),
		"point":      Point{1, 2},
		"pointp":     &Point{1, 2},
		"map":        map[string]int{"a": 1},
		"strs":       []string{"a"},
		"ints":       []int{1},
		"bytes":      []byte("hi"),
		"arr":        [2]int{1, 2},
		"intp":       &n,
		"nilp":       nilPtr,
		"jsonnum":    json.Number("12"),
		"ip":         net.ParseIP("10.0.0.1"),
		"url":        u,
		"anyiface":   any(5),
	}).Info("fields")

	log.WithField("wf_str", "hello").
		WithField("wf_int", 42).
		WithFields(logrus.Fields{"wf_bool": true, "wf_err": err}).
		WithError(err).
		Info("chained")

	logrus.WithField("pkg_str", "ok").WithFields(logrus.Fields{"pkg_num": 3.14}).Info("pkg")
}
