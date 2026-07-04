// Command jray is a CLI utility for "X-ray" inspection of JSON data.
//
// See <https://github.com/michurin/jray>
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const helpMessage = "" +
	"jray [-c] [-s] [-h] <in.json >out.txt\n" +
	"  -c force colored output\n" +
	"  -s shallow output (do not dive into JSON-strings)\n" +
	"  -h help message"

type tokenReader struct {
	dec       *json.Decoder
	lastToken *json.Token
	body      *bytes.Buffer
}

func newDecoder(r io.Reader) *json.Decoder {
	d := json.NewDecoder(r)
	d.UseNumber()
	return d
}

func (r *tokenReader) token() (json.Token, error) {
	if r.lastToken != nil {
		t := *r.lastToken
		r.lastToken = nil
		return t, nil
	}
	t, err := r.dec.Token()
	if err != nil {
		return nil, fmt.Errorf("(%s) %w", r.errContext(), err)
	}
	return t, nil
}

func (r *tokenReader) unread(t json.Token) {
	r.lastToken = &t
}

func (r *tokenReader) errContext() string {
	const contextSize = 20
	offset := r.dec.InputOffset()
	body := r.body.Bytes() // this method won't call for r with r.body==nil
	bodyLen := int64(len(body))
	a := min(max(offset-contextSize, 0), bodyLen)
	for a > 0 && !utf8.RuneStart(body[a]) {
		a--
	}
	b := min(offset+contextSize, bodyLen)
	for b < bodyLen && !utf8.RuneStart(body[b]) {
		b++
	}
	return quotedString(string(body[a:b]), false)
}

type colorTheme struct {
	errPre   string
	errPost  string
	eqPre    string
	eqPost   string
	sepPre   string
	sepPost  string
	keyPre   string
	keyPost  string
	typePre  string
	typePost string
	hintPre  string
	hintPost string
}

var colored colorTheme

func init() {
	const off = "\033[0m"
	colored.errPre = "\033[91m"
	colored.errPost = off
	colored.eqPre = "\033[92m"
	colored.eqPost = off
	colored.sepPre = "\033[43;30m\033[2K"
	colored.sepPost = off
	colored.keyPre = "\033[93m"
	colored.keyPost = off
	colored.typePre = "\033[94m"
	colored.typePost = off
	colored.hintPre = "\033[92m"
	colored.hintPost = off
}

type writer struct {
	c   colorTheme
	out io.Writer
}

func (w *writer) msg(key, val, hint, typ string) {
	if len(hint) > 0 {
		hint = " " + w.c.hintPre + hint + w.c.hintPost
	}
	if len(typ) > 0 {
		typ = " " + w.c.typePre + typ + w.c.typePost
	}
	fmt.Fprintf(w.out, "%s%s%s %s=%s %s%s%s\n", w.c.keyPre, key, w.c.keyPost, w.c.eqPre, w.c.eqPost, val, hint, typ)
}

func (w *writer) err(scope, key, err string) {
	fmt.Fprintf(w.out, "%s%s: [%s] %s%s\n", w.c.errPre, key, scope, err, w.c.errPost)
}

func (w *writer) sep() {
	fmt.Fprintln(w.out, w.c.sepPre+"---"+w.c.sepPost)
}

func array(source *tokenReader, w *writer, deepLook bool, prefix string) bool {
	n := 0
	for {
		pfx := fmt.Sprintf("%s[%d]", prefix, n)
		tkn, err := source.token()
		if errors.Is(err, io.EOF) {
			w.err("array", pfx, "Unexpected EOF")
			return true
		}
		if err != nil {
			w.err("array", pfx, "Parse error: "+err.Error())
			return true
		}
		if t, ok := tkn.(json.Delim); ok {
			switch t {
			case ']':
				if n == 0 {
					w.msg(prefix, "[]", "empty array", "")
				}
				return false
			case '}':
				w.err("array", pfx, "Unexpected delimiter")
				return true
			} // pass [, {
		}
		source.unread(tkn)
		if value(source, w, deepLook, pfx) {
			return true
		}
		n++
	}
}

func object(source *tokenReader, w *writer, deepLook bool, prefix string) bool {
	sep := ""
	if prefix[len(prefix)-1] != '.' { // len(prefix) != 0, always
		sep = "."
	}
	empty := true
	for {
		tkn, err := source.token()
		if errors.Is(err, io.EOF) {
			w.err("object", prefix, "Unexpected EOF")
			return true
		}
		if err != nil {
			w.err("object", prefix, "Parse error: "+err.Error())
			return true
		}
		if t, ok := tkn.(json.Delim); ok {
			if t == '}' {
				if empty {
					w.msg(prefix, "{}", "empty object", "")
				}
				return false
			}
			w.err("object", prefix, "Unexpected delimiter")
			return true
		}
		key, ok := tkn.(string)
		if !ok {
			w.err("object", prefix, fmt.Sprintf("Key is not string: %[1]v (%[1]T)", tkn))
			return false
		}
		if value(source, w, deepLook, prefix+keyPathElement(sep, key)) {
			return true
		}
		empty = false
	}
}

func stringValue(t string, w *writer, deepLook bool, prefix string) {
	if deepLook && extendedStringValue(t, w, deepLook, prefix) {
		return
	}
	w.msg(prefix, t, "", "string")
}

func extendedStringValue(t string, w *writer, deepLook bool, prefix string) bool {
	if startNested([]byte(t), "|", w, deepLook, prefix) {
		return true
	}
	dst := make([]byte, base64.StdEncoding.DecodedLen(len(t)))
	n, err := base64.StdEncoding.Decode(dst, []byte(t))
	if err == nil && startNested(dst[:n], "#", w, deepLook, prefix) {
		return true
	}
	if len(t) == 36 && reUUIDv7.MatchString(t) {
		if ts, err := strconv.ParseInt(t[0:8]+t[9:13], 16, 64); err == nil {
			w.msg(prefix, t, timeString(float64(ts)/1000), "string/UUIDv7")
			return true
		}
	}
	kv := extractQueryValues(t)
	if kv != nil {
		w.msg(prefix, t, "url", "string")
		d := &tokenReader{dec: urlQueryToObject(kv), body: nil}
		value(d, w, deepLook, prefix+" ? ")
		return true
	}
	return false
}

func numverValue(t json.Number, w *writer, deepLook bool, prefix string) {
	if deepLook && extendedNumberValue(t, w, prefix) {
		return
	}
	w.msg(prefix, t.String(), "", "float")
}

func extendedNumberValue(t json.Number, w *writer, prefix string) bool {
	fl, err := t.Float64()
	if err != nil {
		return false
	}
	if fl >= 1_700_000_000 && fl < 2_000_000_000 {
		w.msg(prefix, t.String(), timeString(fl), "float/timestamp")
		return true
	}
	if fl >= 1_700_000_000_000 && fl < 2_000_000_000_000 {
		w.msg(prefix, t.String(), timeString(fl/1000), "float/mstimestamp")
		return true
	}
	return false
}

func value(source *tokenReader, w *writer, deepLook bool, prefix string) bool {
	tkn, err := source.token()
	if errors.Is(err, io.EOF) {
		w.err("value", prefix, "Unexpected EOF")
		return true
	}
	if err != nil {
		w.err("value", prefix, "Parse error: "+err.Error())
		return true
	}
	switch t := tkn.(type) {
	case json.Delim:
		switch t {
		case '{':
			return object(source, w, deepLook, prefix)
		case '[':
			return array(source, w, deepLook, prefix)
		}
	case string:
		stringValue(t, w, deepLook, prefix)
		return false
	case json.Number:
		numverValue(t, w, deepLook, prefix)
		return false
	case bool:
		w.msg(prefix, strconv.FormatBool(t), "", "bool")
		return false
	case nil:
		w.msg(prefix, "null", "", "null")
		return false
	}
	w.err("value", prefix, fmt.Sprintf("Unknown token: %[1]v (%[1]T)", tkn))
	return true
}

// ^01.* matches date range from 10 Nov 2004 to 07 Sep 2039
var reUUIDv7 = regexp.MustCompile("^01[[:xdigit:]]{6}-[[:xdigit:]]{4}-7[[:xdigit:]]{3}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$")

func startNested(t []byte, sep string, w *writer, deepLook bool, prefix string) bool {
	if json.Valid(t) {
		d := &tokenReader{dec: newDecoder(bytes.NewReader(t)), body: nil}
		tkn, err := d.token()
		if err == nil && (tkn == json.Delim('{') || tkn == json.Delim('[')) {
			d.unread(tkn)
			value(d, w, deepLook, prefix+" "+sep+" .")
			return true
		}
	}
	return false
}

func keyPathElement(sep, key string) string {
	if isSimpleKey(key) {
		return sep + key
	}
	return `["` + quotedString(key, true) + `"]`
}

func isSimpleKey(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

var specialSymbols = map[rune][]rune{
	'\n': {'\\', 'n'},
	'\r': {'\\', 'r'},
	'\t': {'\\', 't'},
}

func quotedString(s string, strict bool) string {
	o := []rune(nil)
	for _, r := range s {
		if a, ok := specialSymbols[r]; ok {
			o = append(o, a...)
			continue
		}
		if strict && (r == '\\' || r == '"') {
			o = append(o, '\\')
		}
		o = append(o, r)
	}
	return string(o)
}

func timeString(t float64) string {
	i, f := math.Modf(t)
	fs := strconv.FormatFloat(f, 'g', 6, 64)
	if strings.HasPrefix(fs, "0.") {
		fs = fs[1:]
	} else {
		fs = ""
	}
	return time.Unix(int64(i), int64(f*1_000_000_000)).UTC().Format(time.DateTime) + fs + " UTC"
}

func extractQueryValues(t string) url.Values {
	u, err := url.Parse(t) // URLs
	if err == nil {
		kv := u.Query()
		if nontrivialQuery(kv) {
			return kv
		}
	}
	kv, err := url.ParseQuery(t) // raw query
	if err == nil {
		if nontrivialQuery(kv) {
			return kv
		}
	}
	return nil
}

func urlQueryToObject(kv url.Values) *json.Decoder {
	kk := make([]string, 0, len(kv))
	for k := range kv {
		kk = append(kk, k)
	}
	sort.Strings(kk)
	j := make([]byte, 0) // we have to assemble JSON manually to preserve the order of keys
	j = append(j, '{')
	for _, k := range kk {
		for _, v := range kv[k] {
			if len(j) > 1 {
				j = append(j, ',')
			}
			q, _ := json.Marshal(k)
			j = append(j, q...)
			j = append(j, ':')
			q, _ = json.Marshal(v)
			j = append(j, q...)
		}
	}
	j = append(j, '}')
	return newDecoder(bytes.NewReader(j))
}

func nontrivialQuery(kv url.Values) bool {
	e := 0 // empty values counter
	n := 0 // nonempty
	for k, vv := range kv {
		if len(k) == 0 {
			return false // empty key is weird
		}
		for _, v := range vv {
			if len(v) == 0 {
				e++
			} else {
				n++
			}
		}
	}
	if n >= 3 { // long enough
		return true
	}
	if n > 0 && e == 0 { // not so long, however there is no empty values
		return true
	}
	return false // too simple, we won't dump details
}

func App(in io.Reader, out io.Writer, outStream fs.File, args []string) int {
	o, err := outStream.Stat()
	colorMode := err == nil && o.Mode()&os.ModeCharDevice > 0
	deepLook := true
	for _, o := range args {
		switch o {
		case "-h":
			fmt.Fprintln(out, helpMessage)
			return 0
		case "-c":
			colorMode = true
		case "-s":
			deepLook = false
		}
	}
	w := &writer{out: out}
	if colorMode {
		w.c = colored
	} else {
		w.c.typePre = "("
		w.c.hintPre = "("
		w.c.typePost = ")"
		w.c.hintPost = ")"
	}
	body := new(bytes.Buffer)
	dec := newDecoder(io.TeeReader(in, body))
	for {
		if value(&tokenReader{dec: dec, body: body}, w, deepLook, ".") {
			return 1
		}
		if dec.More() {
			w.sep()
		} else {
			return 0
		}
	}
}

func main() {
	os.Exit(App(os.Stdin, os.Stdout, os.Stdout, os.Args[1:]))
}
