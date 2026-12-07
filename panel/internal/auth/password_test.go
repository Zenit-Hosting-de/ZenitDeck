package auth

import "testing"

var fastParams = Argon2Params{Memory: 1024, Time: 1, Threads: 1}

func TestPasswordHashVerify(t *testing.T) {
	h, err := HashPassword("correct horse battery", fastParams)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		pw      string
		hash    string
		want    bool
		wantErr bool
	}{
		{"correct", "correct horse battery", h, true, false},
		{"wrong", "wrong horse battery", h, false, false},
		{"bad format", "x", "$bcrypt$foo", false, true},
		{"bad salt", "x", "$argon2id$v=19$m=1024,t=1,p=1$!!!$AAAA", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, err := VerifyPassword(tt.pw, tt.hash)
			if (err != nil) != tt.wantErr || ok != tt.want {
				t.Fatalf("ok=%v err=%v", ok, err)
			}
		})
	}
}

func TestValidateNewPassword(t *testing.T) {
	tests := []struct {
		pw      string
		wantErr bool
	}{
		{"short", true},
		{"Password1234", true},
		{"a-sufficiently-long-passphrase", false},
	}
	for _, tt := range tests {
		if err := ValidateNewPassword(tt.pw); (err != nil) != tt.wantErr {
			t.Errorf("%q: err=%v", tt.pw, err)
		}
	}
}
