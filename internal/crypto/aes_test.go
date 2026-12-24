package crypto

import "testing"

func TestTokenCipher_EncryptDecrypt(t *testing.T) {
	cipher, err := NewTokenCipher("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("unexpected error creating cipher: %v", err)
	}

	originalToken := "EAABsbCS1iHgBO1234567890PermanentFacebookPageAccessTokenXYZ"
	encrypted, err := cipher.Encrypt(originalToken)
	if err != nil {
		t.Fatalf("encrypt failed: %v", err)
	}

	if encrypted == originalToken {
		t.Fatalf("encrypted token must not equal plaintext")
	}

	decrypted, err := cipher.Decrypt(encrypted)
	if err != nil {
		t.Fatalf("decrypt failed: %v", err)
	}

	if decrypted != originalToken {
		t.Fatalf("expected %q, got %q", originalToken, decrypted)
	}
}

func TestMaskToken(t *testing.T) {
	masked := MaskToken("EAABsbCS1iHgBO9876")
	if masked != "EAABsb...9876" {
		t.Fatalf("unexpected masked output: %s", masked)
	}
}

func TestTokenCipher_Bound(t *testing.T) {
	cipher, err := NewTokenCipher("bound-test-key")
	if err != nil {
		t.Fatal(err)
	}
	binding := Binding("refresh_token", "org-1", "YOUTUBE", "UC1")
	sealed, err := cipher.EncryptBound("secret", binding)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := cipher.DecryptBound(sealed, binding); err != nil || got != "secret" {
		t.Fatalf("got %q, %v", got, err)
	}
	for name, other := range map[string]string{
		"another organization": Binding("refresh_token", "org-2", "YOUTUBE", "UC1"),
		"another column":       Binding("access_token", "org-1", "YOUTUBE", "UC1"),
		"no binding":           "",
	} {
		if got, err := cipher.DecryptBound(sealed, other); err == nil {
			t.Errorf("%s decrypted to %q", name, got)
		}
	}
	if got, err := cipher.Decrypt(sealed); err == nil {
		t.Errorf("Decrypt read a bound value: %q", got)
	}
	plain, _ := cipher.Encrypt("secret")
	for _, value := range []string{plain, "v2:" + plain, "", "v2:"} {
		if got, err := cipher.DecryptBound(value, binding); err == nil {
			t.Errorf("DecryptBound(%q) = %q", value, got)
		}
	}
	if _, err := cipher.EncryptBound("", binding); err == nil {
		t.Error("an empty token must not be sealed")
	}
}

func TestBindingIsUnambiguous(t *testing.T) {
	seen := map[string][]string{}
	for _, parts := range [][]string{{"a", "b"}, {"ab"}, {"ab", ""}, {"", "ab"}, {"a", "b", ""}, {"1:a", "b"}, {"1:a1:b"}, {}, {""}} {
		b := Binding(parts...)
		if other, dup := seen[b]; dup {
			t.Errorf("%q and %q give the same binding %q", parts, other, b)
		}
		seen[b] = parts
	}
}
