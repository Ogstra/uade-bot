package sso

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

var ErrMFARequired = errors.New("mfa or additional verification required")
var ErrInvalidStartURL = errors.New("sso did not produce a valid enrollment URL")
var ErrLoginTriggerNotFound = errors.New("sso login trigger not found")
var ErrMicrosoftFormNotFound = errors.New("microsoft login form not found")

// ErrInvalidCredentials is returned instead of ErrMFARequired when the final
// Microsoft-hosted page carries one of Microsoft's own documented
// invalid-credentials AADSTS error codes (wrong/expired password, locked
// account -- see isInvalidCredentialsAADSTSCode in mfa_diagnostics.go). Both
// errors leave Relink still on a Microsoft host, but only ErrInvalidCredentials
// means the recovery is "ask the user for a new password" -- ErrMFARequired
// means "fall back to the manual enrollment-link flow". Distinguishing them is
// the entire point of the classification in Relink's IsMicrosoftLogin branch
// below.
var ErrInvalidCredentials = errors.New("uade credentials were rejected")

// microsoftLoginHost is a package-level var (not const) so tests can
// substitute an httptest server's host without touching any other logic --
// same seam pattern as respondTimeout in internal/discordgateway/listeners.go.
var microsoftLoginHost = "login.microsoftonline.com"

const enrollmentStartHost = "inscripcionespia.uade.edu.ar"

// maxMicrosoftHops bounds the auto-continuation loop (interstitials/relay
// pages) that follow a successful Microsoft password submit.
const maxMicrosoftHops = 4

var loginTriggerPattern = regexp.MustCompile(`(?i)iniciar\s*sesi[oó]n`)

// ErrPeriodClosed reports that the portal has enrollment open for some
// period, just not the one that was asked for (for example the summer
// listing is open while the regular term is not). Unlike
// ErrEnrollmentClosed it is not a reason to park the whole account: the
// account's searches for the open period keep running.
var ErrPeriodClosed = errors.New("uade has no enrollment open for the requested period")

type Result struct {
	// StartURL is the regular-term (cuatrimestre) link, kept for callers
	// that predate periods. It is empty when only another period is open.
	StartURL string
	// StartURLs holds every valid start URL found, by period.
	StartURLs map[Periodo]string
	Manual    bool
}

// For returns the start URL for periodo, or "" when that period had no link.
func (r Result) For(periodo Periodo) string {
	if url := r.StartURLs[periodo]; url != "" {
		return url
	}
	if periodo == PeriodoCuatrimestre {
		return r.StartURL
	}
	return ""
}

func MicrosoftEmail(username string) string {
	if strings.Contains(username, "@") {
		return username
	}
	return username + "@uade.edu.ar"
}

func IsMicrosoftLogin(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.EqualFold(u.Hostname(), microsoftLoginHost)
}

func ValidStartURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), enrollmentStartHost) && u.Query().Has("param")
}

// Relink drives the real UADE portal -> Microsoft OIDC -> UADE portal HTTP
// flow (no browser) and returns a fresh inscripcionespia.uade.edu.ar start
// URL. portalURL is the entry point of the SEPARATE enrollment portal
// (typically https://inscripciones.uade.edu.ar/), not an endpoint that
// receives a direct username/password POST.
func Relink(ctx context.Context, client *http.Client, portalURL, user, password string) (Result, error) {
	if client == nil {
		return Result{}, errors.New("sso client is required")
	}
	fetcher, err := newBoundedFetcher(client, portalURL)
	if err != nil {
		return Result{}, err
	}

	pageURL, html, err := fetcher.get(ctx, portalURL)
	if err != nil {
		return Result{}, err
	}

	if !IsMicrosoftLogin(pageURL) {
		pageURL, html, err = followLoginTrigger(ctx, fetcher, pageURL, html)
		if err != nil {
			return Result{}, err
		}
	}

	var hopsUsed int
	if IsMicrosoftLogin(pageURL) {
		pageURL, html, hopsUsed, err = submitMicrosoftLogin(ctx, fetcher, pageURL, html, MicrosoftEmail(user), password)
		if err != nil {
			return Result{}, err
		}
	}

	if IsMicrosoftLogin(pageURL) {
		// Still on a Microsoft host after the password chain means either a
		// real MFA/additional-verification challenge, OR Microsoft rejecting
		// the credentials outright (wrong/expired password, locked account)
		// and re-serving its own login/error page -- both look identical at
		// the "still on login.microsoftonline.com" level, so they must be
		// told apart by Microsoft's own public AADSTS error code
		// (isInvalidCredentialsAADSTSCode, mfa_diagnostics.go) before
		// deciding which sentinel to return. A recognized invalid-credentials
		// code means the correct recovery is a NEW PASSWORD, not the manual
		// enrollment-link flow -- returning ErrMFARequired for that case is
		// exactly the misclassification bug this branch fixes.
		//
		// Any other code (a real MFA code, or none at all -- e.g. a genuinely
		// unrecognized interstitial) still falls through to ErrMFARequired:
		// never guess or submit a challenge/code value we weren't given, and
		// never assume "not a known invalid-credentials code" means "safe to
		// treat as a plain retry" -- fail closed toward the manual path.
		if isInvalidCredentialsAADSTSCode(extractAADSTSCode(html)) {
			return Result{Manual: true}, newInvalidCredentialsError(pageURL, html, hopsUsed)
		}
		// newMFARequiredError enriches the sentinel with non-sensitive
		// diagnostics (AADSTS code if present, host+path without query, hops
		// consumed) recoverable via MFADiagnosticsFrom, while errors.Is(err,
		// ErrMFARequired) still holds for every existing caller (Unwrap
		// returns the sentinel itself -- see mfa_diagnostics.go).
		return Result{Manual: true}, newMFARequiredError(pageURL, html, hopsUsed)
	}

	// The final portal page's raw HTML is only a shell -- confirmed via the
	// network trace of the live portal captured 2026-07-12 (see
	// fetchInscripcionesPartial's header comment for the full evidence): a
	// real browser fires two same-origin AJAX GETs unconditionally on page
	// load (never gated behind the Bootstrap tab click), and only the second
	// response actually contains the enrollment panels this function
	// searches for. Best-effort: merged into html (never replacing it) so
	// BootstrapTabPresent (already confirmed present in the shell) is never
	// lost from diagnostics, and any error here (network failure, non-2xx,
	// or a portal/test fixture that simply doesn't implement these routes)
	// silently falls back to extracting from the shell alone -- unchanged
	// behavior from before this fix existed.
	extractionHTML := html
	if _, ajaxHTML, ajaxErr := fetchInscripcionesPartial(ctx, fetcher, pageURL); ajaxErr == nil {
		extractionHTML = html + ajaxHTML
	}

	startURLs, err := extractStartURLs(extractionHTML)
	if err != nil {
		// newInvalidStartURLError enriches the sentinel with non-sensitive
		// diagnostics (a.inscribite count, distinct data-tipolink values,
		// Bootstrap tab presence, host+path without query) recoverable via
		// StartURLDiagnosticsFrom, while errors.Is(err, ErrInvalidStartURL)
		// still holds for every existing caller (Unwrap returns the sentinel
		// itself -- see start_url_diagnostics.go).
		return Result{}, newInvalidStartURLError(pageURL, extractionHTML)
	}
	for periodo, startURL := range startURLs {
		if !ValidStartURL(startURL) {
			delete(startURLs, periodo)
		}
	}
	if len(startURLs) == 0 {
		return Result{}, newInvalidStartURLError(pageURL, extractionHTML)
	}
	return Result{StartURL: startURLs[PeriodoCuatrimestre], StartURLs: startURLs}, nil
}

// fetchInscripcionesPartial replicates two same-origin AJAX GET requests a
// real browser fires unconditionally on page load of the portal's landing
// page -- never gated behind the Bootstrap tab click, and never visible to a
// pure-HTTP client that doesn't execute JS. Confirmed via the historical
// network trace of the live portal captured 2026-07-12: immediately after
// "/" finishes loading its own static
// resources, the browser issues GET /Home/ValidarUsuario, and -- only once
// THAT responds -- GET /Home/ObtenerInscripciones (their request/response
// timestamps are chained ~1ms apart, not parallel). Neither URL has a
// corresponding "navigated" event in that log (unlike the real "/"
// navigation immediately before them), confirming both are background
// XHR/fetch calls, not page navigations. ObtenerInscripciones's response is
// what the shell HTML (the raw response to GET "/") never contains: the
// a.inscribite/data-linkid markup extractStartURL searches for -- confirmed
// indirectly (the spike's own security constraint never logs response
// bodies) by that response being immediately followed in the log by
// requests for icon images that only exist inside the enrollment listing's
// own markup (virtual_on.png, intensivo.png, tarde.png, maniana.png,
// noche.png, explicacion-02.png, link_aqui.png, warning.png) -- a browser
// only discovers and fetches <img> resources once HTML referencing them has
// actually been inserted into the live DOM.
//
// Best-effort by design: on any error (network failure, non-2xx, a
// portal/test fixture that doesn't implement these routes at all) the
// caller falls back to the original shell HTML unchanged -- this never
// blocks or fails Relink on its own. ValidarUsuario is only ever fetched to
// replicate the real sequencing (its own response body is discarded); if it
// errors, ObtenerInscripciones is never attempted either, mirroring how the
// real page's own JS only fires the second call from the first call's
// success handler.
//
// X-Requested-With: XMLHttpRequest is set on both (see
// boundedFetcher.getAjax in client.go) -- SPECULATIVE, not independently
// confirmed against these two specific endpoints (network-log.json records
// method/url/status only, never headers). It mirrors jQuery's own default
// for $.get()/$.ajax(), and classic ASP.NET MVC (the framework this site's
// /bundles/* paths indicate) commonly branches on exactly this header via
// Request.IsAjaxRequest(). If the live checkpoint still returns
// ErrInvalidStartURL after this change, this header assumption is the first
// thing to verify against the real site's actual request headers (e.g. via
// browser devtools during a manual login).
func fetchInscripcionesPartial(ctx context.Context, fetcher boundedFetcher, pageURL string) (finalURL, html string, err error) {
	validateURL, err := resolveURL(pageURL, "/Home/ValidarUsuario")
	if err != nil {
		return "", "", err
	}
	if _, _, err := fetcher.getAjax(ctx, validateURL); err != nil {
		return "", "", err
	}

	obtenerURL, err := resolveURL(pageURL, "/Home/ObtenerInscripciones")
	if err != nil {
		return "", "", err
	}
	return fetcher.getAjax(ctx, obtenerURL)
}

// findLoginTrigger locates the portal's own "Iniciar sesión" element -- the
// step confirmed live to exist by explore-sso-flow.js, but not confirmed at
// the raw-HTTP level (the spike used Playwright's role locators). Matches
// the first a/button/input[type=submit] whose visible text (or, for a
// submit input, its value attribute) matches "iniciar sesión".
func findLoginTrigger(doc *goquery.Document) (*goquery.Selection, error) {
	var trigger *goquery.Selection
	doc.Find("a, button, input[type=submit]").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		text := strings.TrimSpace(s.Text())
		if goquery.NodeName(s) == "input" {
			value, _ := s.Attr("value")
			text = strings.TrimSpace(value)
		}
		if loginTriggerPattern.MatchString(text) {
			trigger = s
			return false
		}
		return true
	})
	if trigger == nil {
		return nil, ErrLoginTriggerNotFound
	}
	return trigger, nil
}

// resolveLoginTrigger turns a located trigger element into a navigable
// request: a navigable <a href> is a GET, anything else (button/submit
// input, or a decorative <a> with no real href) is resolved via its
// containing <form> as a POST with that form's own values (a self-post to
// pageURL when the form has no action, common in ADFS/Azure AD).
func resolveLoginTrigger(trigger *goquery.Selection, pageURL string) (method, target string, values url.Values, err error) {
	if goquery.NodeName(trigger) == "a" {
		href, exists := trigger.Attr("href")
		href = strings.TrimSpace(href)
		if exists && href != "" && href != "#" && !strings.HasPrefix(strings.ToLower(href), "javascript:") {
			resolved, rErr := resolveURL(pageURL, href)
			if rErr != nil {
				return "", "", nil, rErr
			}
			return http.MethodGet, resolved, nil, nil
		}
	}
	form := trigger.Closest("form")
	if form.Length() == 0 {
		return "", "", nil, ErrLoginTriggerNotFound
	}
	target = pageURL
	if action, _ := form.Attr("action"); strings.TrimSpace(action) != "" {
		resolved, rErr := resolveURL(pageURL, action)
		if rErr != nil {
			return "", "", nil, rErr
		}
		target = resolved
	}
	return http.MethodPost, target, collectFormValues(form), nil
}

func followLoginTrigger(ctx context.Context, fetcher boundedFetcher, pageURL, html string) (string, string, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return "", "", ErrLoginTriggerNotFound
	}
	trigger, err := findLoginTrigger(doc)
	if err != nil {
		return "", "", err
	}
	method, target, values, err := resolveLoginTrigger(trigger, pageURL)
	if err != nil {
		return "", "", err
	}
	if method == http.MethodGet {
		return fetcher.get(ctx, target)
	}
	return fetcher.post(ctx, target, values)
}

// collectFormValues reunites every named input inside form. This
// automatically captures whatever anti-forgery hidden field the server
// happens to use (__RequestVerificationToken, PPFT, canary, or anything
// else) without needing to know its name ahead of time -- every hidden gets
// resubmitted, not just the two visible fields.
func collectFormValues(form *goquery.Selection) url.Values {
	values := url.Values{}
	form.Find("input[name]").Each(func(_ int, input *goquery.Selection) {
		name, _ := input.Attr("name")
		if name == "" {
			return
		}
		typ, _ := input.Attr("type")
		typ = strings.ToLower(strings.TrimSpace(typ))
		if typ == "checkbox" || typ == "radio" {
			if _, checked := input.Attr("checked"); !checked {
				return
			}
		}
		value, _ := input.Attr("value")
		values.Set(name, value)
	})
	return values
}

// submitMicrosoftLogin replaces the old two-step "find an <input>, submit
// email, then find another <input>, submit password" chain -- confirmed
// live during the 03.3-17 checkpoint attempt that Microsoft's raw HTML
// never serves those <input> elements at all (see
// 03.3-17-live-verification-notes.md, "Paso 3"). Instead it reads the
// $Config blob Microsoft actually ships and sends a single combined POST
// with both credentials plus $Config's own anti-forgery/session values.
func submitMicrosoftLogin(ctx context.Context, fetcher boundedFetcher, pageURL, html, email, password string) (finalURL, finalHTML string, hopsUsed int, err error) {
	cfg, err := parseMicrosoftConfig(html)
	if err != nil {
		return "", "", 0, err
	}

	target, err := resolveURL(pageURL, cfg.URLPost)
	if err != nil {
		return "", "", 0, err
	}

	values := url.Values{}
	// Confirmed by 03.3-17-live-verification-notes.md ($Config extracted
	// live, "Paso 3"): urlPost/sFT/sCtx/canary/sessionId are the only five
	// fields that section verified. login/loginfmt/passwd are the two
	// credential fields the flow exists to submit.
	values.Set("login", email)
	values.Set("loginfmt", email)
	values.Set("passwd", password)
	values.Set("flowToken", cfg.SFT)
	values.Set("ctx", cfg.SCtx)
	values.Set("canary", cfg.Canary)
	values.Set("hpgrequestid", cfg.SessionID)

	// Everything below this line is a SPECULATIVE default, NOT confirmed
	// live -- 03.3-17-live-verification-notes.md only documents the five
	// $Config fields above. These mirror the general "ests" hidden-field
	// pattern other Microsoft/Azure AD login automation tooling reports,
	// but have not been observed against the real UADE tenant. If 03.3-17
	// fails again at this exact step, THIS block is the first place to
	// adjust.
	values.Set("ps", "2")               // credential-type selector: password
	values.Set("psRNGCDefaultType", "") // no alternate credential offered by a headless client
	values.Set("psRNGCEntropy", "")     // no client-side entropy to report
	values.Set("psRNGCSLK", "")         // no saved-login-key from a headless client
	values.Set("PPSX", "")              // no persistent-session continuation token
	values.Set("NewUser", "1")          // marks a fresh login attempt, not a cached account tile
	values.Set("FoundMSAs", "")         // no consumer (MSA) accounts detected; tenant is work/school
	values.Set("fspost", "0")           // not a password-recovery flow
	values.Set("i21", "0")              // inert telemetry counter placeholder
	values.Set("i19", "0")              // inert telemetry counter placeholder
	values.Set("CookieDisclosure", "0") // cookie-consent banner does not apply to a headless client
	values.Set("IsFidoSupported", "1")  // declaring modern support does not trigger extra challenges on the happy path
	values.Set("isSignupPost", "0")     // this is a login, not a signup
	values.Set("DfpArtifact", "")       // no device-fingerprint artifact; a plain net/http client never generates one

	nextURL, nextHTML, err := fetcher.post(ctx, target, values)
	if err != nil {
		return "", "", 0, err
	}
	if !IsMicrosoftLogin(nextURL) {
		return nextURL, nextHTML, 0, nil
	}
	return continueMicrosoftChain(ctx, fetcher, nextURL, nextHTML)
}

// buildMicrosoftContinuePostValues builds the minimal POST body for
// auto-continuing through a $Config-only Microsoft interstitial (no
// server-rendered <form>) -- the same generalization submitMicrosoftLogin
// already applies to the login step itself. Four of the six fields reuse
// exactly the $Config values the server just served (same mapping already
// used by submitMicrosoftLogin: flowToken/ctx/canary/hpgrequestid from
// SFT/SCtx/Canary/SessionID). The remaining two, LoginOptions="1" and
// type="28", are SPECULATIVE and NOT confirmed live -- they mirror the
// general "ests" KMSI ("Stay signed in?") hidden-field pattern other
// Microsoft/Azure AD login automation tooling reports, but have not been
// observed against the real UADE tenant. If the 03.3-17 checkpoint fails
// again at this exact step, THIS block is the first place to adjust (same
// spirit as the speculative block already in submitMicrosoftLogin).
func buildMicrosoftContinuePostValues(cfg microsoftConfig) url.Values {
	values := url.Values{}
	values.Set("flowToken", cfg.SFT)
	values.Set("ctx", cfg.SCtx)
	values.Set("canary", cfg.Canary)
	values.Set("hpgrequestid", cfg.SessionID)
	values.Set("LoginOptions", "1")
	values.Set("type", "28")
	return values
}

// continueViaMicrosoftConfig attempts to auto-continue a Microsoft page that
// has no server-rendered <form> by parsing a $Config blob instead -- the
// same generalization submitMicrosoftLogin already applies to the login
// step, reused here via parseMicrosoftConfig without duplicating any
// parsing logic. attempted=false (with err=nil) means "no $Config either",
// i.e. a genuinely unknown page: the caller must preserve the original
// fail-closed behavior rather than treating this as success. attempted=true
// with a non-nil err means the $Config WAS found but resolving its target or
// posting to it failed -- a real error, never to be treated as silent
// "could not continue".
func continueViaMicrosoftConfig(ctx context.Context, fetcher boundedFetcher, pageURL, html string) (nextURL, nextHTML string, attempted bool, err error) {
	cfg, cfgErr := parseMicrosoftConfig(html)
	if cfgErr != nil {
		return "", "", false, nil
	}

	target, resolveErr := resolveURL(pageURL, cfg.URLPost)
	if resolveErr != nil {
		return "", "", true, resolveErr
	}

	values := buildMicrosoftContinuePostValues(cfg)
	nextURL, nextHTML, postErr := fetcher.post(ctx, target, values)
	if postErr != nil {
		return "", "", true, postErr
	}
	return nextURL, nextHTML, true, nil
}

// continueMicrosoftChain auto-continues through interstitials such as
// "Stay signed in?" and any auto-submit relay page, bounded to
// maxMicrosoftHops. It only ever resubmits values the server already served
// as hidden/default fields -- it never fabricates or completes a field it
// wasn't given, so it can never evade a real challenge; a real challenge
// simply exhausts the loop and Relink falls into ErrMFARequired. When a hop
// has no <form>, it now ALSO tries continueViaMicrosoftConfig (parsing a
// $Config blob instead) before giving up -- the same generalization
// submitMicrosoftLogin already applies to the login step. A page with
// neither a <form> nor a parseable $Config is still genuinely unknown and
// preserves the original fail-closed return byte for byte.
func continueMicrosoftChain(ctx context.Context, fetcher boundedFetcher, pageURL, html string) (finalURL, finalHTML string, hopsUsed int, err error) {
	currentURL, currentHTML := pageURL, html
	hop := 0
	for ; IsMicrosoftLogin(currentURL) && hop < maxMicrosoftHops; hop++ {
		doc, docErr := goquery.NewDocumentFromReader(strings.NewReader(currentHTML))
		if docErr != nil {
			return currentURL, currentHTML, hop, nil
		}
		form := doc.Find("form").First()
		if form.Length() == 0 {
			nextURL, nextHTML, attempted, cfgErr := continueViaMicrosoftConfig(ctx, fetcher, currentURL, currentHTML)
			if !attempted {
				// No <form>, no $Config either -- genuinely unknown page,
				// preserve the original fail-closed behavior unchanged.
				return currentURL, currentHTML, hop, nil
			}
			if cfgErr != nil {
				return "", "", hop, cfgErr
			}
			currentURL, currentHTML = nextURL, nextHTML
			continue
		}
		values := collectFormValues(form)
		target := currentURL
		if action, _ := form.Attr("action"); strings.TrimSpace(action) != "" {
			resolved, rErr := resolveURL(currentURL, action)
			if rErr != nil {
				return "", "", hop, rErr
			}
			target = resolved
		}
		nextURL, nextHTML, postErr := fetcher.post(ctx, target, values)
		if postErr != nil {
			return "", "", hop, postErr
		}
		currentURL, currentHTML = nextURL, nextHTML
	}
	return currentURL, currentHTML, hop, nil
}

// extractStartURL reads the enrollment start URL straight out of the
// data-linkid attribute -- no click needed, and no Bootstrap tab activation
// needed either: data-linkid sits in the served HTML regardless of the
// display:none tab-pane state. It first scopes to the .panel.panel-primary
// block whose own heading (.lbl-inscripciones) starts with "Asignaturas" via
// asignaturasPanel (panel.go), then searches for the
// a.inscribite[data-tipolink="InscripcionAsignatura"] link ONLY within that
// panel -- data-tipolink alone is NOT unique (UADE's MRI listing carries the
// exact same value and sits earlier in the DOM), so scoping by class and
// data-tipolink without also scoping by panel silently picks MRI's link
// instead of the correct one. This is a real production bug already fixed
// in the earlier Node implementation (confirmed 2026-07-12) that this Go port
// had replicated -- see panel.go's header comment. Fails closed (ErrInvalidStartURL)
// when no Asignaturas panel exists at all, when that panel has no matching
// link, or when the matching link has no non-empty data-linkid.
func extractStartURL(html string) (string, error) {
	startURLs, err := extractStartURLs(html)
	if err != nil {
		return "", err
	}
	if startURL := startURLs[PeriodoCuatrimestre]; startURL != "" {
		return startURL, nil
	}
	return startURLs[PeriodoVerano], nil
}

// extractStartURLs applies extractStartURL's panel scoping to every
// Asignaturas panel and returns the first link found for each period. Fails
// closed (ErrInvalidStartURL) when no Asignaturas panel carries a usable
// link at all.
func extractStartURLs(html string) (map[Periodo]string, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, ErrInvalidStartURL
	}
	found := make(map[Periodo]string)
	asignaturasPanels(doc).Each(func(_ int, panel *goquery.Selection) {
		periodo := panelPeriodo(panelLabel(panel))
		if found[periodo] != "" {
			return
		}
		link := panel.Find(inscripcionAsignaturaLinkSelector).First()
		if link.Length() == 0 {
			return
		}
		startURL, exists := link.Attr("data-linkid")
		if exists && strings.TrimSpace(startURL) != "" {
			found[periodo] = startURL
		}
	})
	if len(found) == 0 {
		return nil, ErrInvalidStartURL
	}
	return found, nil
}
