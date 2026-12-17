package meta

import (
	"bytes"
	"strings"
	"testing"
)

// Every typed flag method, asserted against the exact wire bytes it produces.
func TestRequest_FlagMethods_WireFormat(t *testing.T) {
	tests := []struct {
		name  string
		build func(r *Request) *Request
		want  string // expected Flags content, including leading spaces
	}{
		{name: "AddOpaque", build: func(r *Request) *Request { return r.AddOpaque("tok42") }, want: " Otok42"},
		{name: "AddQuiet", build: func(r *Request) *Request { return r.AddQuiet() }, want: " q"},
		{name: "AddBase64Key", build: func(r *Request) *Request { return r.AddBase64Key() }, want: " b"},
		{name: "AddReturnKey", build: func(r *Request) *Request { return r.AddReturnKey() }, want: " k"},
		{name: "AddReturnValue", build: func(r *Request) *Request { return r.AddReturnValue() }, want: " v"},
		{name: "AddReturnCAS", build: func(r *Request) *Request { return r.AddReturnCAS() }, want: " c"},
		{name: "AddReturnTTL", build: func(r *Request) *Request { return r.AddReturnTTL() }, want: " t"},
		{name: "AddReturnClientFlags", build: func(r *Request) *Request { return r.AddReturnClientFlags() }, want: " f"},
		{name: "AddReturnSize", build: func(r *Request) *Request { return r.AddReturnSize() }, want: " s"},
		{name: "AddReturnHit", build: func(r *Request) *Request { return r.AddReturnHit() }, want: " h"},
		{name: "AddReturnLastAccess", build: func(r *Request) *Request { return r.AddReturnLastAccess() }, want: " l"},
		{name: "AddTTL", build: func(r *Request) *Request { return r.AddTTL(60) }, want: " T60"},
		{name: "AddCAS", build: func(r *Request) *Request { return r.AddCAS(12345) }, want: " C12345"},
		{name: "AddExplicitCAS", build: func(r *Request) *Request { return r.AddExplicitCAS(99) }, want: " E99"},
		{name: "AddClientFlags", build: func(r *Request) *Request { return r.AddClientFlags(7) }, want: " F7"},
		{name: "AddNoLRUBump", build: func(r *Request) *Request { return r.AddNoLRUBump() }, want: " u"},
		{name: "AddRecache", build: func(r *Request) *Request { return r.AddRecache(30) }, want: " R30"},
		{name: "AddVivify", build: func(r *Request) *Request { return r.AddVivify(120) }, want: " N120"},
		{name: "AddMode custom", build: func(r *Request) *Request { return r.AddMode("S") }, want: " MS"},
		{name: "AddModeSet", build: func(r *Request) *Request { return r.AddModeSet() }, want: " MS"},
		{name: "AddModeAdd", build: func(r *Request) *Request { return r.AddModeAdd() }, want: " ME"},
		{name: "AddModeReplace", build: func(r *Request) *Request { return r.AddModeReplace() }, want: " MR"},
		{name: "AddModeAppend", build: func(r *Request) *Request { return r.AddModeAppend() }, want: " MA"},
		{name: "AddModePrepend", build: func(r *Request) *Request { return r.AddModePrepend() }, want: " MP"},
		{name: "AddInvalidate", build: func(r *Request) *Request { return r.AddInvalidate() }, want: " I"},
		{name: "AddDelta", build: func(r *Request) *Request { return r.AddDelta(5) }, want: " D5"},
		{name: "AddInitialValue", build: func(r *Request) *Request { return r.AddInitialValue(100) }, want: " J100"},
		{name: "AddModeIncrement", build: func(r *Request) *Request { return r.AddModeIncrement() }, want: " MI"},
		{name: "AddModeDecrement", build: func(r *Request) *Request { return r.AddModeDecrement() }, want: " MD"},
		{name: "AddRemoveValue", build: func(r *Request) *Request { return r.AddRemoveValue() }, want: " x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.build(NewRequest(CmdGet, "key", nil))
			if got := req.Flags.String(); got != tt.want {
				t.Errorf("Flags = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRequest_FlagMethods_Chaining(t *testing.T) {
	req := NewRequest(CmdSet, "key", []byte("v")).AddTTL(60).AddModeAdd().AddReturnCAS()
	want := " T60 ME c"
	if got := req.Flags.String(); got != want {
		t.Errorf("Flags = %q, want %q", got, want)
	}

	var buf bytes.Buffer
	if err := WriteRequest(&buf, req); err != nil {
		t.Fatalf("WriteRequest failed: %v", err)
	}
	wantWire := "ms key 1 T60 ME c\r\nv\r\n"
	if got := buf.String(); got != wantWire {
		t.Errorf("wire = %q, want %q", got, wantWire)
	}
}

func TestFlags_Methods(t *testing.T) {
	t.Run("IsEmpty and Reset", func(t *testing.T) {
		var f Flags
		if !f.IsEmpty() {
			t.Error("zero value must be empty")
		}
		f.Add(FlagQuiet)
		if f.IsEmpty() {
			t.Error("must not be empty after Add")
		}
		f.Reset()
		if !f.IsEmpty() {
			t.Error("must be empty after Reset")
		}
	})

	t.Run("Clone is independent", func(t *testing.T) {
		var f Flags
		f.AddInt(FlagTTL, 60)
		clone := f.Clone()
		f.Reset()
		f.Add(FlagQuiet)
		if got := clone.String(); got != " T60" {
			t.Errorf("clone = %q, want %q (must not alias the original)", got, " T60")
		}
	})

	t.Run("AddTokenBytes", func(t *testing.T) {
		var f Flags
		f.AddTokenBytes(FlagOpaque, []byte("abc"))
		if got := f.String(); got != " Oabc" {
			t.Errorf("flags = %q, want %q", got, " Oabc")
		}
	})

	t.Run("AddInt64 negative value", func(t *testing.T) {
		var f Flags
		f.AddInt64(FlagTTL, -1)
		if got := f.String(); got != " T-1" {
			t.Errorf("flags = %q, want %q", got, " T-1")
		}
	})

	t.Run("Get returns first match", func(t *testing.T) {
		var f Flags
		f.AddInt(FlagTTL, 1)
		f.AddInt(FlagTTL, 2)
		token, ok := f.Get(FlagTTL)
		if !ok || string(token) != "1" {
			t.Errorf("Get = %q/%v, want %q/true", token, ok, "1")
		}
	})

	t.Run("Get flag without token returns nil true", func(t *testing.T) {
		var f Flags
		f.Add(FlagWin)
		token, ok := f.Get(FlagWin)
		if !ok || token != nil {
			t.Errorf("Get = %q/%v, want nil/true", token, ok)
		}
	})

	t.Run("Get missing flag", func(t *testing.T) {
		var f Flags
		f.Add(FlagWin)
		token, ok := f.Get(FlagStale)
		if ok || token != nil {
			t.Errorf("Get = %q/%v, want nil/false", token, ok)
		}
	})

	t.Run("Get on flags with extra spaces", func(t *testing.T) {
		f := flagsOnWire("  v   c123 ")
		token, ok := f.Get(FlagReturnCAS)
		if !ok || string(token) != "123" {
			t.Errorf("Get = %q/%v, want %q/true", token, ok, "123")
		}
	})
}

// TestFlags_EveryAddSeparates pins the invariant the opaque Flags type exists
// to guarantee: whatever an Add method appends, it appends its own separator,
// so the first flag can never merge into the key that precedes it on the wire.
func TestFlags_EveryAddSeparates(t *testing.T) {
	adds := map[string]func(*Flags){
		"Add":            func(f *Flags) { f.Add(FlagReturnValue) },
		"AddTokenBytes":  func(f *Flags) { f.AddTokenBytes(FlagOpaque, []byte("abc")) },
		"AddTokenString": func(f *Flags) { f.AddTokenString(FlagOpaque, "abc") },
		"AddInt":         func(f *Flags) { f.AddInt(FlagTTL, 60) },
		"AddInt cached":  func(f *Flags) { f.AddInt(FlagTTL, 3600) },
		"AddInt64":       func(f *Flags) { f.AddInt64(FlagTTL, -1) },
		"AddUint64":      func(f *Flags) { f.AddUint64(FlagCAS, 42) },
	}

	for name, add := range adds {
		t.Run(name, func(t *testing.T) {
			var f Flags
			add(&f)
			if wire := f.String(); wire[0] != ' ' {
				t.Errorf("first flag = %q, want a leading separator", wire)
			}

			req := &Request{Command: CmdDelete, Key: "0", Flags: f}
			buf := &bytes.Buffer{}
			if err := WriteRequest(buf, req); err != nil {
				t.Fatalf("WriteRequest() error = %v", err)
			}
			if got, want := buf.String(), "md 0"+f.String()+"\r\n"; got != want {
				t.Errorf("WriteRequest() = %q, want %q", got, want)
			}
		})
	}
}

func TestFlags_Validate_AcceptsEveryDefinedFlag(t *testing.T) {
	for _, flagType := range definedFlagTypes {
		t.Run(string(flagType), func(t *testing.T) {
			var f Flags
			if takesToken(flagType) {
				f.AddTokenString(flagType, "1")
			} else {
				f.Add(flagType)
			}
			if err := f.Validate(); err != nil {
				t.Errorf("Validate() = %v, want nil", err)
			}
		})
	}
}

func TestFlags_Validate(t *testing.T) {
	t.Run("built by hand in package", func(t *testing.T) {
		tests := []struct {
			name    string
			flags   Flags
			wantErr bool
		}{
			{name: "empty", flags: Flags{}},
			{name: "ordinary", flags: flagsOnWire(" v c t")},
			{name: "opaque at the limit", flags: flagsOnWire(" O" + strings.Repeat("x", MaxOpaqueLength))},
			{name: "opaque one byte over", flags: flagsOnWire(" O" + strings.Repeat("x", MaxOpaqueLength+1)), wantErr: true},
			{name: "a long token is fine for a flag that is not opaque", flags: flagsOnWire(" M" + strings.Repeat("S", MaxOpaqueLength+1))},
			{name: "flag type is CR", flags: flagsOnWire(" \r"), wantErr: true},
			{name: "flag type is LF", flags: flagsOnWire(" \n"), wantErr: true},
			{name: "first letters of the ASCII range", flags: flagsOnWire(" A Z a z")},
			{name: "flag type is a symbol memcached runs the value after", flags: flagsOnWire(" !x"), wantErr: true},
			{name: "flag type is a digit", flags: flagsOnWire(" 1"), wantErr: true},
			{name: "flag type is between Z and a", flags: flagsOnWire(" [x"), wantErr: true},
			{name: "flag type is just before A", flags: flagsOnWire(" @"), wantErr: true},
			{name: "flag type is just after z", flags: flagsOnWire(" {"), wantErr: true},
			{name: "flag type is NUL", flags: flagsOnWire(" \x00"), wantErr: true},
			{name: "flag type is not ASCII", flags: flagsOnWire(" \x80"), wantErr: true},
			{name: "a space in a token starts a flag that is not a letter", flags: flagsOnWire(" T0 !x"), wantErr: true},
			{name: "flag after the first is not a letter", flags: flagsOnWire(" v !x"), wantErr: true},
			{name: "token carries CR", flags: flagsOnWire(" Otok\rmn"), wantErr: true},
			{name: "token carries LF", flags: flagsOnWire(" Otok\nmn"), wantErr: true},
			{name: "token carries NUL", flags: flagsOnWire(" Otok\x00"), wantErr: true},
			{name: "token carries DEL", flags: flagsOnWire(" Otok\x7f"), wantErr: true},
			{name: "flags without a token", flags: flagsOnWire(" v q k b s t f c h l u x I")},
			{name: "token flags with their tokens", flags: flagsOnWire(" C1 D1 E1 F1 J1 MS N1 Oa R1 T1")},
			{name: "token flag without its token, before another flag", flags: flagsOnWire(" T v"), wantErr: true},
			// Byte-identical to an opaque "a b" once flattened: only the Add
			// methods can tell, see "recorded by the Add methods".
			{name: "opaque then the base64-key flag", flags: flagsOnWire(" Oa b")},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := tt.flags.Validate()
				if tt.wantErr == (err == nil) {
					t.Errorf("Validate() = %v, wantErr %v", err, tt.wantErr)
				}
			})
		}
	})

	t.Run("every token flag needs its token", func(t *testing.T) {
		for _, flagType := range []FlagType{
			FlagCAS, FlagDelta, FlagExplicitCAS, FlagClientFlags, FlagInitialValue,
			FlagMode, FlagVivify, FlagOpaque, FlagRecache, FlagTTL,
		} {
			t.Run(string(flagType), func(t *testing.T) {
				var f Flags
				f.AddTokenString(flagType, "")
				err := f.Validate()
				if err == nil {
					t.Fatalf("Validate() = nil, want an error for %q", f.String())
				}
				if got, want := err.Error(), "flag "+string(flagType)+" needs a token"; got != want {
					t.Errorf("Validate() error = %q, want %q", got, want)
				}
			})
		}
	})

	t.Run("recorded by the Add methods", func(t *testing.T) {
		tests := []struct {
			name string
			add  func(*Flags)
		}{
			{name: "token with a space", add: func(f *Flags) { f.AddTokenString(FlagOpaque, "a b") }},
			{name: "token bytes with a space", add: func(f *Flags) { f.AddTokenBytes(FlagOpaque, []byte("a b")) }},
			{name: "token starting with a space", add: func(f *Flags) { f.AddTokenString(FlagOpaque, " a") }},
			{name: "token ending with a space", add: func(f *Flags) { f.AddTokenString(FlagOpaque, "a ") }},
			{name: "token with a control byte", add: func(f *Flags) { f.AddTokenString(FlagOpaque, "a\x00b") }},
			{name: "opaque too long", add: func(f *Flags) { f.AddTokenString(FlagOpaque, strings.Repeat("x", MaxOpaqueLength+1)) }},
			{name: "flag type is a space", add: func(f *Flags) { f.Add(FlagType(' ')) }},
			{name: "flag type is LF", add: func(f *Flags) { f.Add(FlagType('\n')) }},
			{name: "int flag type is a digit", add: func(f *Flags) { f.AddInt(FlagType('9'), 1) }},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var f Flags
				tt.add(&f)
				if err := f.Validate(); err == nil {
					t.Fatalf("Validate() = nil, want an error for %q", f.String())
				}

				if err := f.Clone().Validate(); err == nil {
					t.Error("Clone().Validate() = nil, want the recorded error to travel with the clone")
				}

				f.Reset()
				if err := f.Validate(); err != nil {
					t.Errorf("Validate() after Reset() = %v, want nil", err)
				}
			})
		}
	})

	t.Run("a space in a token says so", func(t *testing.T) {
		// The marker goes before the flag: at the start of the flags, or at
		// the end of the previous flag's token.
		for name, previous := range map[string]func(*Flags){
			"first flag":    func(*Flags) {},
			"after a flag":  func(f *Flags) { f.Add(FlagReturnValue) },
			"after a token": func(f *Flags) { f.AddInt(FlagTTL, 60) },
		} {
			t.Run(name, func(t *testing.T) {
				var f Flags
				previous(&f)
				f.AddTokenString(FlagOpaque, "a b")

				err := f.Validate()
				if err == nil {
					t.Fatal("Validate() = nil, want an error")
				}
				if got, want := err.Error(), "contains a space"; !strings.Contains(got, want) {
					t.Errorf("Validate() error = %q, want it to mention %q", got, want)
				}
			})
		}
	})
}

// definedFlagTypes lists every FlagType constant of the package.
var definedFlagTypes = []FlagType{
	FlagBase64Key, FlagReturnKey, FlagOpaque, FlagQuiet, FlagReturnCAS,
	FlagReturnClientFlags, FlagReturnSize, FlagReturnTTL, FlagReturnValue,
	FlagReturnHit, FlagReturnLastAccess, FlagCAS, FlagExplicitCAS, FlagTTL,
	FlagClientFlags, FlagNoLRUBump, FlagRecache, FlagVivify, FlagMode,
	FlagInvalidate, FlagDelta, FlagInitialValue, FlagRemoveValue, FlagWin,
	FlagStale, FlagAlreadyWon,
}
