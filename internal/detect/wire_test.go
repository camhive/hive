package detect

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/camhive/hive/internal/pull"
)

// frame is an answer as it goes over the pipe.
func frame(text string, rest []byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(4+len(text)+len(rest)))
	b = binary.BigEndian.AppendUint32(b, uint32(len(text)))
	return append(append(b, text...), rest...)
}

// scene is what a test's picture says: the text itself, or the text in the
// IDR slice of a keyframe that came through a pull.Ring.
func scene(payload []byte) string {
	if i := bytes.LastIndex(payload, []byte("\x00\x00\x01\x65")); i >= 0 {
		payload = payload[i+4:]
	}
	return string(payload)
}

// The example of docs/protocol/detect.md, and the header table's offsets.
func TestRequestHeader(t *testing.T) {
	for want, r := range map[string]request{
		"0000000c 00000001 02000000 00000000": {},
		"0000000f 00000001 01010101 00000000": {codec: codecH264, crop: 1, payload: []byte{1, 2, 3}},
		"0000000d 00000001 01020200 00000000": {codec: codecH265, full: true, payload: []byte{1}},
		"0000000e 00000001 01030150 00000000": {codec: codecJPEG, crop: 80, payload: []byte{1, 2}},
	} {
		if got := hex.EncodeToString(r.header(1)); got != strings.ReplaceAll(want, " ", "") {
			t.Errorf("%+v: %s, want %s", r, got, want)
		}
	}
}

func TestKeyframeRequest(t *testing.T) {
	for _, c := range []struct {
		k    pull.Keyframe
		want codec // 0: not sent
	}{
		{pull.Keyframe{Codec: pull.H264, Data: []byte{1}}, codecH264},
		{pull.Keyframe{Codec: pull.H265, Data: make([]byte, 8<<20)}, codecH265},
		{pull.Keyframe{Codec: pull.H265, Data: make([]byte, 8<<20+1)}, 0},
		{pull.Keyframe{Codec: pull.H264}, 0},
		{pull.Keyframe{Codec: "av1", Data: []byte{1}}, 0},
	} {
		r, ok := keyframeRequest(c.k, true)
		if ok != (c.want != 0) || r.codec != c.want || ok && (!r.full || len(r.payload) != len(c.k.Data)) {
			t.Errorf("%s with %d bytes: codec %d, %v", c.k.Codec, len(c.k.Data), r.codec, ok)
		}
	}
}

func TestReadFrame(t *testing.T) {
	text, rest, err := readFrame(bytes.NewReader(frame(`{"id":1}`, []byte("rgb"))))
	if err != nil || string(text) != `{"id":1}` || string(rest) != "rgb" {
		t.Fatalf("%q %q %v", text, rest, err)
	}
	largest := frame("{}", make([]byte, 1<<20-4-2))
	if _, rest, err := readFrame(bytes.NewReader(largest)); err != nil || len(rest) != 1<<20-6 {
		t.Fatalf("the largest answer: %d bytes, %v", len(rest), err)
	}
	if text, rest, err := readFrame(bytes.NewReader(frame("", nil))); err != nil || len(text)+len(rest) != 0 {
		t.Fatalf("the smallest answer: %q %q %v", text, rest, err)
	}
}

func TestReadFrameRefuses(t *testing.T) {
	whole := frame(`{"id":1}`, nil)
	for name, c := range map[string]struct {
		in   []byte
		want error
	}{
		"over 1 MiB":                {frame("{}", make([]byte, 1<<20-4-2+1)), errMalformed},
		"a huge length":             {[]byte{0xff, 0xff, 0xff, 0xff, 0, 0, 0, 1}, errMalformed},
		"a length under 4":          {[]byte{0, 0, 0, 3, 0, 0, 0, 0}, errMalformed},
		"JSON longer than the rest": {[]byte{0, 0, 0, 6, 0, 0, 0, 3, '{', '}'}, errMalformed},
		"nothing":                   {nil, errClosed},
		"cut in the length":         {whole[:3], errClosed},
		"cut in the JSON":           {whole[:12], errClosed},
	} {
		if _, _, err := readFrame(bytes.NewReader(c.in)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

const readyText = `{"id":0,"status":"ready","protocol":1,"version":"0.1.0","model":"m","codecs":["h264","h265","jpeg"],` +
	`"classes":["person","bicycle","car"],"min_score":0.2,"confinement":{"no_new_privs":true,"landlock":6,"seccomp":true},"new":[1]}`

func TestReady(t *testing.T) {
	r, err := parseReady([]byte(readyText), nil, false)
	if err != nil || r.Version != "0.1.0" || r.person != 1 || !r.confined() {
		t.Fatalf("%+v, %v", r, err)
	}
	moved := strings.Replace(readyText, `"person","bicycle"`, `"bicycle","person"`, 1)
	if r, err := parseReady([]byte(moved), nil, false); err != nil || r.person != 2 {
		t.Fatalf("person as the second class: %+v, %v", r, err)
	}
}

// What the protocol just allows.
func TestTheLimitsThemselvesAreAccepted(t *testing.T) {
	text := strings.NewReplacer(`"classes":["person","bicycle","car"]`, `"classes":["person"`+strings.Repeat(`,"x"`, 254)+`]`, `0.2`, `0`).Replace(readyText)
	if _, err := parseReady([]byte(text), nil, false); err != nil {
		t.Errorf("255 classes, scores from 0: %v", err)
	}
	if _, err := parseReady([]byte(strings.Replace(readyText, `0.2`, `1`, 1)), nil, false); err != nil {
		t.Errorf("scores from 1: %v", err)
	}
	hundred := `{"class":"person","score":1,"box":[0,0,1,1]}` + strings.Repeat(`,{"class":"person","score":0.2,"box":[0.5,0.5,0.5,0.5]}`, 99)
	answer := `{"id":7,"status":"ok","width":1920,"height":1088,"detections":[` + hundred + `],"crop":{"detection":0,"width":320,"height":1}}`
	if a, err := parse7(t, answer, make([]byte, 320*3)); err != nil || a.best.score != 1 {
		t.Errorf("100 detections: %v", err)
	}
	if _, err := parse7(t, strings.Replace(answer, `"width":320,"height":1`, `"width":1,"height":320`, 1), make([]byte, 320*3)); err != nil {
		t.Errorf("a crop of 1x320: %v", err)
	}
}

func TestReadyRefused(t *testing.T) {
	without := func(old, repl string) string {
		if !strings.Contains(readyText, old) {
			t.Fatalf("no %q in the ready message", old)
		}
		return strings.Replace(readyText, old, repl, 1)
	}
	many := `"classes":["person"` + strings.Repeat(`,"x"`, 255) + `]`
	for name, c := range map[string]struct {
		text string
		want error
	}{
		"another protocol":   {without(`"protocol":1`, `"protocol":2`), errProtocol},
		"no protocol":        {without(`"protocol":1,`, ``), errProtocol},
		"seccomp false":      {without(`"seccomp":true`, `"seccomp":false`), errUnconfined},
		"no confinement":     {without(`,"confinement":{"no_new_privs":true,"landlock":6,"seccomp":true}`, ``), errUnconfined},
		"no_new_privs false": {without(`"no_new_privs":true`, `"no_new_privs":false`), errUnconfined},
		"no person":          {without(`"person"`, `"dog"`), errMalformed},
		"too many classes":   {without(`"classes":["person","bicycle","car"]`, many), errMalformed},
		"another status":     {without(`"ready"`, `"ok"`), errMalformed},
		"another id":         {without(`"id":0`, `"id":1`), errMalformed},
		"no codecs":          {without(`"codecs":["h264","h265","jpeg"],`, ``), errMalformed},
		"a floor above 1":    {without(`0.2`, `1.2`), errMalformed},
		"not JSON":           {"camhive", errMalformed},
	} {
		if _, err := parseReady([]byte(c.text), nil, false); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if _, err := parseReady([]byte(readyText), []byte{1}, false); !errors.Is(err, errMalformed) {
		t.Errorf("bytes after the ready message: %v", err)
	}
}

func TestUnconfinedReadyOnlyWithTheOverride(t *testing.T) {
	text := []byte(strings.Replace(readyText, `"seccomp":true`, `"seccomp":false`, 1))
	if r, err := parseReady(text, nil, true); err != nil || r.confined() {
		t.Fatalf("%+v, %v", r, err)
	}
}

// answers parses against request 7, a detect request on a sub stream.
func parse7(t *testing.T, text string, rest []byte) (answer, error) {
	t.Helper()
	r, err := parseReady([]byte(readyText), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return r.parse(7, request{codec: codecH264, crop: r.person, payload: []byte{1}}, []byte(text), rest)
}

const foundText = `{"id":7,"status":"ok","width":640,"height":360,"detections":[` +
	`{"class":"car","score":0.9,"box":[0,0,1,1]},` +
	`{"class":"person","score":0.6631,"box":[0.1234,0.2,0.2468,0.9]},` +
	`{"class":"person","score":0.3,"box":[0.5,0.5,0.6,0.6]}],` +
	`"crop":{"detection":1,"width":2,"height":3}}`

func TestAnswerWithAPerson(t *testing.T) {
	rgb := make([]byte, 2*3*3)
	a, err := parse7(t, foundText, rgb)
	if err != nil {
		t.Fatal(err)
	}
	if a.best == nil || a.best.score != 0.6631 || a.best.box != (Box{0.1234, 0.2, 0.2468, 0.9}) || a.best.width != 2 || a.best.height != 3 || len(a.best.rgb) != 18 {
		t.Fatalf("best %+v", a.best)
	}
}

// Two persons of the same score: the sidecar crops the first it lists. The
// crop may be as large as the picture.
func TestTheFirstOfEqualPersonsIsTheBest(t *testing.T) {
	text := `{"id":7,"status":"ok","width":2,"height":3,"detections":[` +
		`{"class":"person","score":0.5,"box":[0,0,0.5,1]},{"class":"person","score":0.5,"box":[0.5,0,1,1]}],"crop":{"detection":0,"width":2,"height":3}}`
	a, err := parse7(t, text, make([]byte, 18))
	if err != nil || a.best == nil || a.best.box != (Box{0, 0, 0.5, 1}) {
		t.Fatalf("%+v, %v", a.best, err)
	}
}

func TestWhichCodecsASidecarOffers(t *testing.T) {
	r, err := parseReady([]byte(strings.Replace(readyText, `"h265",`, ``, 1)), nil, false)
	if err != nil || !r.offers(codecH264) || r.offers(codecH265) || !r.offers(codecJPEG) {
		t.Fatalf("offers %v, %v", r.Codecs, err)
	}
}

func TestAnswersWithoutAPerson(t *testing.T) {
	for text, want := range map[string]answer{
		`{"id":7,"status":"ok","width":360,"height":640,"detections":[]}`:                                            {},
		`{"id":7,"status":"ok","width":1920,"height":1088,"detections":[{"class":"car","score":1,"box":[0,0,1,1]}]}`: {},
		`{"id":7,"status":"no_decision","code":"decode_failed","message":"h264: bad"}`:                               {refused: "decode_failed", message: "h264: bad"},
		`{"id":7,"status":"error","code":"bad_request","message":"no"}`:                                              {refused: "bad_request", message: "no"},
	} {
		if got, err := parse7(t, text, nil); err != nil || got != want {
			t.Errorf("%s: %+v, %v", text, got, err)
		}
	}
}

func TestSelfTestAnswer(t *testing.T) {
	r, _ := parseReady([]byte(readyText), nil, false)
	if _, err := r.parse(8, request{}, []byte(`{"id":8,"status":"ok"}`), nil); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"id":8,"status":"error","code":"self_test_failed","message":"x"}`,
		`{"id":8,"status":"error","code":"bad_request","message":"x"}`,
		`{"id":8,"status":"no_decision","code":"unsupported","message":"x"}`,
	} {
		if _, err := r.parse(8, request{}, []byte(bad), nil); !errors.Is(err, errSelfTest) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestAnswerRefused(t *testing.T) {
	with := func(old, repl string) string {
		if !strings.Contains(foundText, old) {
			t.Fatalf("no %q in the answer", old)
		}
		return strings.Replace(foundText, old, repl, 1)
	}
	rgb := make([]byte, 18)
	hundredOne := `[` + strings.Repeat(`{"class":"person","score":0.5,"box":[0,0,1,1]},`, 100) + `{"class":"person","score":0.5,"box":[0,0,1,1]}]`
	for name, c := range map[string]struct {
		text string
		rest []byte
	}{
		"another id":                   {with(`"id":7`, `"id":8`), rgb},
		"no id":                        {with(`"id":7,`, ``), rgb},
		"another status":               {with(`"ok"`, `"fine"`), rgb},
		"garbage":                      {`{"id":7,`, nil},
		"text behind the JSON":         {`{"id":7,"status":"no_decision","code":"too_large"} x`, nil},
		"bytes behind a refusal":       {`{"id":7,"status":"no_decision","code":"too_large"}`, rgb},
		"an unknown refusal":           {`{"id":7,"status":"no_decision","code":"tired"}`, nil},
		"an unknown error":             {`{"id":7,"status":"error","code":"tired"}`, nil},
		"no width":                     {with(`"width":640,`, ``), rgb},
		"a negative height":            {with(`"height":360`, `"height":-360`), rgb},
		"wider than asked":             {with(`"width":640`, `"width":1921`), rgb},
		"short side over the limit":    {with(`"width":640,"height":360`, `"width":1100,"height":1089`), rgb},
		"an unknown class":             {with(`"car"`, `"cart"`), rgb},
		"a score over 1":               {with(`0.9,"box"`, `1.1,"box"`), rgb},
		"a score under the floor":      {with(`"score":0.3`, `"score":0.1`), rgb},
		"not sorted":                   {with(`"score":0.3`, `"score":0.7`), rgb},
		"a number too large":           {with(`0.6631`, `1e999`), rgb},
		"NaN":                          {with(`0.6631`, `NaN`), rgb},
		"box left of the picture":      {with(`[0.1234`, `[-0.1`), rgb},
		"box right of the picture":     {with(`0.2468`, `1.0001`), rgb},
		"box turned around":            {with(`[0.1234`, `[0.3`), rgb},
		"box upside down":              {with(`0.2,0.2468`, `0.95,0.2468`), rgb},
		"box of three":                 {with(`[0,0,1,1]`, `[0,0,1]`), rgb},
		"box of five":                  {with(`[0,0,1,1]`, `[0,0,1,1,1]`), rgb},
		"more than 100":                {`{"id":7,"status":"ok","width":640,"height":360,"detections":` + hundredOne + `,"crop":{"detection":0,"width":2,"height":3}}`, rgb},
		"no crop":                      {with(`,"crop":{"detection":1,"width":2,"height":3}`, ``), nil},
		"crop of nobody":               {`{"id":7,"status":"ok","width":640,"height":360,"detections":[],"crop":{"detection":0,"width":2,"height":3}}`, rgb},
		"bytes without a crop":         {`{"id":7,"status":"ok","width":640,"height":360,"detections":[]}`, rgb},
		"crop of the car":              {with(`"detection":1`, `"detection":0`), rgb},
		"crop of the second person":    {with(`"detection":1`, `"detection":2`), rgb},
		"crop short of a byte":         {foundText, rgb[:17]},
		"crop over by a byte":          {foundText, append(rgb, 0)},
		"crop of no width":             {with(`"width":2`, `"width":0`), nil},
		"crop wider than the picture":  {with(`"width":640`, `"width":1`), rgb},
		"crop higher than the picture": {with(`"height":360`, `"height":2`), rgb},
		"crop too wide":                {with(`"width":2`, `"width":321`), make([]byte, 321*3*3)},
		"crop too high":                {with(`"width":2,"height":3}`, `"width":2,"height":321}`), make([]byte, 321*2*3)},
		"negative crop":                {with(`"width":2,"height":3`, `"width":-2,"height":-3`), rgb},
	} {
		if a, err := parse7(t, c.text, c.rest); !errors.Is(err, errMalformed) {
			t.Errorf("%s: %+v, %v", name, a, err)
		}
	}
}

func TestErrorsThatEndTheSidecar(t *testing.T) {
	for _, id := range []int{0, 7} { // both answers may carry id 0
		for _, code := range []string{"internal", "bad_length"} {
			if _, err := parse7(t, fmt.Sprintf(`{"id":%d,"status":"error","code":%q,"message":"x"}`, id, code), nil); !errors.Is(err, errGaveUp) {
				t.Errorf("%s with id %d: %v", code, id, err)
			}
		}
	}
	if _, err := parse7(t, `{"id":9,"status":"error","code":"internal","message":"x"}`, nil); !errors.Is(err, errMalformed) {
		t.Errorf("internal for another request: %v", err)
	}
}

// The size limit is the one that was asked for.
func TestAFullStreamMayBeLarger(t *testing.T) {
	r, _ := parseReady([]byte(readyText), nil, false)
	for size, fits := range map[[2]int]bool{
		{3840, 2160}: true, {2160, 3840}: true, {3841, 2160}: false, {3840, 2161}: false, {2161, 3840}: false, {0, 100}: false, {100, 0}: false, {1, 1}: true,
	} {
		text := fmt.Sprintf(`{"id":7,"status":"ok","width":%d,"height":%d,"detections":[]}`, size[0], size[1])
		if _, err := r.parse(7, request{codec: codecH264, full: true}, []byte(text), nil); (err == nil) != fits {
			t.Errorf("%v: %v", size, err)
		}
	}
}

func TestTheSidecarsTextIsCutForTheLog(t *testing.T) {
	a, err := parse7(t, `{"id":7,"status":"no_decision","code":"decode_failed","message":"`+strings.Repeat("x", 10_000)+`"}`, nil)
	if err != nil || len(a.message) != maxText {
		t.Fatalf("%d bytes, %v", len(a.message), err)
	}
}

// Nor does anything else it says reach the log at length.
func TestNoErrorCarriesMuchOfTheSidecarsText(t *testing.T) {
	long := strings.Repeat("9", 100_000)
	for _, text := range []string{
		`{"id":7,"status":"ok","width":` + long + `}`,
		`{"id":7,"status":"` + long + `"}`,
		`{"id":7,"status":"error","code":"internal","message":"` + long + `"}`,
		strings.Replace(foundText, `"car"`, `"`+long+`"`, 1),
	} {
		if _, err := parse7(t, text, nil); err == nil || len(err.Error()) > 2*maxText+100 {
			t.Errorf("%.40s: an error of %d bytes", text, len(fmt.Sprint(err)))
		}
	}
	r, err := parseReady([]byte(strings.NewReplacer("0.1.0", long, `"m"`, `"`+long+`"`).Replace(readyText)), nil, false)
	if err != nil || len(r.Version) > maxText || len(r.Model) > maxText {
		t.Errorf("version of %d bytes, model of %d, %v", len(r.Version), len(r.Model), err)
	}
}

// Whatever the sidecar writes, nothing that reaches the sink breaks its
// promises.
func FuzzAnswer(f *testing.F) {
	f.Add(frame(foundText, make([]byte, 18)))
	f.Add(frame(`{"id":7,"status":"ok","width":640,"height":360,"detections":[]}`, nil))
	f.Add(frame(`{"id":7,"status":"no_decision","code":"too_large"}`, nil))
	f.Fuzz(func(t *testing.T, in []byte) {
		text, rest, err := readFrame(bytes.NewReader(in))
		if err != nil {
			return
		}
		a, err := parse7(t, string(text), rest)
		if err != nil || a.best == nil {
			return
		}
		b := a.best
		if !(b.score >= 0.2 && b.score <= 1) || !(0 <= b.box.Left && b.box.Left <= b.box.Right && b.box.Right <= 1) || !(0 <= b.box.Top && b.box.Top <= b.box.Bottom && b.box.Bottom <= 1) {
			t.Fatalf("%+v", b)
		}
		if b.width < 1 || b.width > 320 || b.height < 1 || b.height > 320 || len(b.rgb) != b.width*b.height*3 {
			t.Fatalf("crop %dx%d with %d bytes", b.width, b.height, len(b.rgb))
		}
	})
}
