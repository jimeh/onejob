package status

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestText(t *testing.T) {
	long := strings.Repeat("ü", maxText)
	for name, tt := range map[string]struct{ text, want string }{
		"usual":               {`octo/alpha#123: "größer" <b>`, `octo/alpha#123: "größer" <b>`},
		"escape sequence":     {"\x1b[2J\x1b]0;x\x07", "\uFFFD[2J\uFFFD]0;x\uFFFD"},
		"lines":               {"a\r\nb\tc", "a\uFFFD\uFFFDb\uFFFDc"},
		"control of 8 bits":   {"a\u009b2J", "a\uFFFD2J"},
		"direction and width": {"a\u202eb\u200bc\u2066d\ufeffe", "a\uFFFDb\uFFFDc\uFFFDd\uFFFDe"},
		"line separator":      {"a\u2028b", "a\uFFFDb"},
		"not UTF-8":           {"a\xff\xfeb", "a\uFFFD\uFFFDb"},
		"longest":             {long, long},
		"too long":            {"begin" + long + "cause", "begin" + strings.Repeat("ü", 144) + "…" + strings.Repeat("ü", 145) + "cause"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Text(tt.text).String(); got != tt.want {
				t.Errorf("String = %q, want %q", got, tt.want)
			}
			data, err := json.Marshal(Text(tt.text))
			var sent string
			if err != nil || json.Unmarshal(data, &sent) != nil || sent != tt.want {
				t.Errorf("JSON = %s, error = %v, want %q", data, err, tt.want)
			}
			// The one who reads it does not rely on the one who sent it.
			if data, err = json.Marshal(strings.ToValidUTF8(tt.text, "\uFFFD")); err != nil {
				t.Fatal(err)
			}
			var got Text
			if err := json.Unmarshal(data, &got); err != nil || !strings.HasPrefix(string(got), tt.want[:1]) ||
				string(got) != Text(string(got)).String() {
				t.Errorf("read %q, error = %v", string(got), err)
			}
		})
	}
}

// A Sentence differs from a Text only in its limit.
func TestSentence(t *testing.T) {
	half := strings.Repeat("ü", maxSentence/2)
	for name, tt := range map[string]struct{ text, want string }{
		"control characters": {"a\x1b[2J\nb", "a\uFFFD[2J\uFFFDb"},
		"longest":            {half + half, half + half},
		"too long":           {"begin" + half + half + "cause", "begin" + half[:len(half)-12] + "…" + half[:len(half)-10] + "cause"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Sentence(tt.text).String(); got != tt.want {
				t.Errorf("String = %q, want %q", got, tt.want)
			}
			data, err := json.Marshal(Problem{Text: Sentence(tt.text)})
			var sent struct{ Text string }
			if err != nil || json.Unmarshal(data, &sent) != nil || sent.Text != tt.want {
				t.Errorf("JSON = %s, error = %v, want %q", data, err, tt.want)
			}
			// The one who reads it does not rely on the one who sent it.
			if data, err = json.Marshal(map[string]string{"text": tt.text}); err != nil {
				t.Fatal(err)
			}
			var got Problem
			if err := json.Unmarshal(data, &got); err != nil || string(got.Text) != tt.want {
				t.Errorf("read %q, error = %v, want %q", string(got.Text), err, tt.want)
			}
		})
	}
}

// Every field for a text must have the type Text or Sentence, unless only onejob decides what
// it says.
func TestNoPlainText(t *testing.T) {
	constant := map[string]bool{"Compute.State": true, "Machine.State": true, "Problem.Code": true}
	seen := map[string]bool{}
	var check func(where string, typ reflect.Type)
	check = func(where string, typ reflect.Type) {
		switch {
		case typ == reflect.TypeFor[Text](), typ == reflect.TypeFor[Sentence](), typ == reflect.TypeFor[time.Time]():
			return
		case typ.Kind() == reflect.Struct:
			for field := range typ.Fields() {
				check(typ.Name()+"."+field.Name, field.Type)
			}
		case typ.Kind() == reflect.Pointer, typ.Kind() == reflect.Slice:
			check(where, typ.Elem())
		case typ.Kind() == reflect.Int, typ.Kind() == reflect.Bool:
		case constant[where] && typ == reflect.TypeFor[string]():
			seen[where] = true
		default:
			t.Errorf("%s has the type %s", where, typ)
		}
	}
	check("", reflect.TypeFor[Status]())
	if len(seen) != len(constant) {
		t.Errorf("found only %v of %v", seen, constant)
	}
}

// What a later version adds within the same format must not break the text.
func TestWriteUnknown(t *testing.T) {
	s := &Status{Compute: []Compute{{Name: "london", Used: true, State: "\x1bnew"}}, Machines: []Machine{{State: "new\n"}}}
	var b strings.Builder
	if err := Write(&b, s); err != nil {
		t.Fatal(err)
	}
	if text := b.String(); !strings.Contains(text, "\uFFFDnew") || !strings.Contains(text, "new\uFFFD") {
		t.Errorf("text = %q", text)
	}
}
