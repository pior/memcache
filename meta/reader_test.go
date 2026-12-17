package meta

import (
	"bufio"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

var allStatuses = []StatusType{StatusHD, StatusVA, StatusEN, StatusNF, StatusNS, StatusEX, StatusMN, StatusME, StatusOK}

// acceptedStatuses returns the statuses ValidateResponse accepts for req, as a
// space-separated string, so a wrong table shows up as a readable diff.
func acceptedStatuses(req *Request, respErr error) string {
	var accepted []string
	for _, status := range allStatuses {
		if ValidateResponse(req, &Response{Status: status, Error: respErr}) == nil {
			accepted = append(accepted, string(status))
		}
	}
	return strings.Join(accepted, " ")
}

func TestValidateResponse(t *testing.T) {
	const all = "HD VA EN NF NS EX MN ME OK"

	tests := []struct {
		name string
		req  *Request
		want string
	}{
		{"mg with v", NewRequest(CmdGet, "k", nil).AddReturnValue(), "VA EN"},
		{"mg with v among other flags", NewRequest(CmdGet, "k", nil).AddReturnCAS().AddReturnValue(), "VA EN"},
		{"mg with v and C", NewRequest(CmdGet, "k", nil).AddReturnValue().AddCAS(1), "HD VA EN"},
		{"mg without v", NewRequest(CmdGet, "k", nil).AddReturnCAS(), "HD EN"},
		{"mg with C, without v", NewRequest(CmdGet, "k", nil).AddCAS(1), "HD EN"},
		{"mg quiet with v", NewRequest(CmdGet, "k", nil).AddReturnValue().AddQuiet(), "VA EN"},
		{"ms", NewRequest(CmdSet, "k", []byte("v")), "HD NF NS EX"},
		{"md", NewRequest(CmdDelete, "k", nil), "HD NF NS EX"},
		{"ma with v", NewRequest(CmdArithmetic, "k", nil).AddReturnValue(), "VA NF NS EX"},
		{"ma without v", NewRequest(CmdArithmetic, "k", nil), "HD NF NS EX"},
		{"me", NewRequest(CmdDebug, "k", nil), "EN ME"},
		{"mn", NewRequest(CmdNoOp, "", nil), "MN"},
		{"flush_all", NewRequest(CmdFlushAll, "", nil), "OK"},
		{"custom command", NewRequest(CmdType("mx"), "k", nil), all},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := acceptedStatuses(tt.req, nil); got != tt.want {
				t.Errorf("accepted statuses = %q, want %q", got, tt.want)
			}
		})

		t.Run(tt.name+" with protocol error", func(t *testing.T) {
			// ERROR, CLIENT_ERROR and SERVER_ERROR can follow any command.
			if got := acceptedStatuses(tt.req, &ServerError{Message: "out of memory"}); got != all {
				t.Errorf("accepted statuses = %q, want %q", got, all)
			}
		})
	}

	t.Run("rejection closes the connection", func(t *testing.T) {
		err := ValidateResponse(NewRequest(CmdGet, "k", nil).AddReturnValue(), &Response{Status: StatusHD})

		if _, ok := errors.AsType[*ParseError](err); !ok {
			t.Fatalf("error = %v (%T), want *ParseError", err, err)
		}
		if !ShouldCloseConnection(err) {
			t.Error("ShouldCloseConnection = false, want true")
		}
		if got, want := err.Error(), "parse error: unexpected HD reply to mg"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	})
}

// Replies observed from memcached to "mg <key> b k v" (or "mg <key> b k" for
// the HD one) for an item created by "ma <key> b N0 J5", where the raw key is
// "a b\r\nEN\r\nx", "plainkey" or "eA== b".
const (
	base64ReplyFixed      = "VA 1 kYSBiDQpFTg0KeA== b\r\n5\r\n" // 1.6.47
	base64ReplyRawPlain   = "VA 1 kplainkey\r\n7\r\n"           // 1.6.45
	base64ReplyRawSpace   = "HD ka b\r\nEN\r\nx\r\n"            // 1.6.45: one reply split into three lines
	base64ReplyFakeBase64 = "VA 1 keA== b\r\n5\r\n"             // 1.6.45, raw key "eA== b" passes for base64
)

func TestValidateResponse_ReturnedBase64Key(t *testing.T) {
	bk := func() *Request { return NewRequest(CmdGet, "a2V5", nil).AddBase64Key().AddReturnKey().AddReturnValue() }

	tests := []struct {
		name    string
		req     *Request
		reply   string
		wantErr bool
	}{
		{"base64 key returned with b", bk(), base64ReplyFixed, false},
		{"raw key without b", bk(), base64ReplyRawPlain, true},
		{"raw key with a space faking the b flag", NewRequest(CmdGet, "a2V5", nil).AddBase64Key().AddReturnKey(), base64ReplyRawSpace, true},
		// Indistinguishable from a real base64 key: the reply stays in step,
		// only the returned key is wrong.
		{"raw key that is valid base64", bk(), base64ReplyFakeBase64, false},
		{"b without k returns no key", NewRequest(CmdGet, "a2V5", nil).AddBase64Key().AddReturnValue(), "VA 1\r\n5\r\n", false},
		{"k without b may return a raw key", NewRequest(CmdGet, "key", nil).AddReturnKey().AddReturnValue(), base64ReplyRawPlain, false},
		{"base64 key not padded", bk(), "VA 1 kYSBi b\r\n5\r\n", false},
		{"empty key token", bk(), "VA 1 k b\r\n5\r\n", true},
		{"base64 of a key over 250 bytes", bk(), "VA 1 k" + base64.StdEncoding.EncodeToString(make([]byte, MaxKeyLength+1)) + " b\r\n5\r\n", true},
		{"base64 of a 250-byte key", bk(), "VA 1 k" + base64.StdEncoding.EncodeToString(make([]byte, MaxKeyLength)) + " b\r\n5\r\n", false},
		{"protocol error", bk(), "CLIENT_ERROR bad data chunk\r\n", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp Response
			if err := ReadResponse(bufio.NewReader(strings.NewReader(tt.reply)), &resp); err != nil {
				t.Fatalf("ReadResponse() error = %v", err)
			}

			err := ValidateResponse(tt.req, &resp)
			if tt.wantErr == (err == nil) {
				t.Fatalf("ValidateResponse() = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				if _, ok := errors.AsType[*ParseError](err); !ok {
					t.Errorf("error = %T, want *ParseError so the connection is closed", err)
				}
			}
		})
	}
}
