package sso

import (
	"strings"
	"testing"
)

// The MFA page lists the account's second-factor methods in
// $Config.arrUserProofs. Building MFA support needs to know which ones an
// account offers; nothing else from that list may leave the page -- each
// entry also carries the masked phone number.
const mfaPageHTML = `<html><body><script>$Config={"arrUserProofs":[` +
	`{"authMethodId":"PhoneAppNotification","data":"PhoneAppNotification","display":"+XX XXXXXXX12","isDefault":true},` +
	`{"authMethodId":"OneWaySMS","data":"OneWaySMS","display":"+XX XXXXXXX12","isDefault":false},` +
	`{"authMethodId":"PhoneAppNotification","display":"dup"}],` +
	`"urlBeginAuth":"https://login.microsoftonline.com/common/SAS/BeginAuth","urlEndAuth":"https://login.microsoftonline.com/common/SAS/EndAuth","sFT":"SECRET-FLOW-TOKEN"};</script></body></html>`

func TestAuthMethodsListsOnlyTheMethodIdentifiers(t *testing.T) {
	got := extractMicrosoftAuthMethods(mfaPageHTML)

	if strings.Join(got, ",") != "PhoneAppNotification,OneWaySMS" {
		t.Fatalf("methods = %v, want [PhoneAppNotification OneWaySMS]", got)
	}
}

func TestAuthMethodsNeverLeakThePhoneOrTheFlowToken(t *testing.T) {
	err := newMFARequiredError("https://login.microsoftonline.com/common/login", mfaPageHTML, 2)
	diag, ok := MFADiagnosticsFrom(err)
	if !ok {
		t.Fatal("no diagnostics")
	}
	text := strings.Join(diag.AuthMethods, " ")
	for _, leak := range []string{"XX", "12", "SECRET-FLOW-TOKEN"} {
		if strings.Contains(text, leak) {
			t.Fatalf("auth methods leak %q: %v", leak, diag.AuthMethods)
		}
	}
	if len(diag.AuthMethods) != 2 {
		t.Fatalf("diagnostics methods = %v", diag.AuthMethods)
	}
}

// Anything that is not a bare identifier is dropped, so a changed page shape
// can never route a phone number or a token through this field.
func TestAuthMethodsDropAnythingThatIsNotAnIdentifier(t *testing.T) {
	html := `<script>$Config={"arrUserProofs":[{"authMethodId":"+54 9 11 5555-5555"},{"authMethodId":"PhoneAppOTP"},{"authMethodId":""}]};</script>`
	if got := extractMicrosoftAuthMethods(html); len(got) != 1 || got[0] != "PhoneAppOTP" {
		t.Fatalf("methods = %v, want only PhoneAppOTP", got)
	}
}

func TestAuthMethodsOnAPageWithoutTheList(t *testing.T) {
	if got := extractMicrosoftAuthMethods(`<html>no config</html>`); len(got) != 0 {
		t.Fatalf("methods = %v, want none", got)
	}
}
