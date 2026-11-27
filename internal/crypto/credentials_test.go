package crypto

import "testing"

func TestEncryptDecryptRoundTrip(t *testing.T) {
	c, err := Encrypt("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff", "123", Credentials{UADEUsername: "u", UADEPassword: "p", UADEStartURL: "https://x"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := Decrypt("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff", "123", c)
	if err != nil {
		t.Fatal(err)
	}
	if out.UADEUsername != "u" || out.UADEPassword != "p" || out.UADEStartURL != "https://x" {
		t.Fatalf("unexpected %+v", out)
	}
}

func TestDecryptRejectsWrongUser(t *testing.T) {
	c, _ := Encrypt("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff", "123", Credentials{UADEUsername: "u", UADEPassword: "p"})
	if _, err := Decrypt("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff", "999", c); err == nil {
		t.Fatal("expected auth failure")
	}
}

// Credentials encrypted before the summer link existed must keep decrypting:
// every stored account would otherwise lose its credentials on upgrade.
func TestCiphertextFromBeforeTheSummerLinkStillDecrypts(t *testing.T) {
	const key = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	type previousShape struct {
		UADEUsername string `json:"uadeUsername"`
		UADEPassword string `json:"uadePassword"`
		UADEStartURL string `json:"uadeStartUrl"`
	}
	// Encrypt the exact JSON the previous struct produced, then decrypt it
	// with the current one.
	old, err := encryptJSON(key, "123", previousShape{"u", "p", "https://x?param=1"})
	if err != nil {
		t.Fatal(err)
	}

	got, err := Decrypt(key, "123", old)

	if err != nil {
		t.Fatalf("old ciphertext no longer decrypts: %v", err)
	}
	if got.UADEUsername != "u" || got.UADEPassword != "p" || got.UADEStartURL != "https://x?param=1" || got.UADEStartURLVerano != "" {
		t.Fatalf("decrypted = %+v", got)
	}
}

// Each listing keeps its own start URL; setting one never touches another.
func TestStartURLsAreKeptPerListing(t *testing.T) {
	var c Credentials
	c.SetStartURL("cuatrimestre", "https://x?param=c")
	c.SetStartURL("verano", "https://x?param=v")
	c.SetStartURL("mri", "https://x?param=m")

	for periodo, want := range map[string]string{"cuatrimestre": "https://x?param=c", "verano": "https://x?param=v", "mri": "https://x?param=m", "": "https://x?param=c"} {
		if got := c.StartURLFor(periodo); got != want {
			t.Fatalf("StartURLFor(%q) = %q, want %q", periodo, got, want)
		}
	}
}
