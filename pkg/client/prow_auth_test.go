package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testTokenEnv = "TEST_PROW_TOKEN"
const secretToken = "sha256~super-secret-token"

// authServer is an https server that records the Authorization header of
// every request. All httptest TLS servers share one certificate, so the
// client of one trusts the others.
func authServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func privateDeck(srv *httptest.Server) Deck {
	return Deck{Name: "private", DeckURL: srv.URL, GCSWebURL: srv.URL, Buckets: []string{"bkt"}, TokenEnv: testTokenEnv}
}

func TestProwAuth_SendsTokenToDeckHosts(t *testing.T) {
	t.Setenv(testTokenEnv, " "+secretToken+"\n")
	srv, seen := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	c := NewProw(nil, srv.Client())
	obj, err := c.Open(context.Background(), privateDeck(srv), "logs/j/1/build-log.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	obj.Body.Close()
	if got := (*seen)[0]; got != "Bearer "+secretToken {
		t.Errorf("Authorization = %q", got)
	}
}

func TestProwAuth_NoTokenForPublicDeck(t *testing.T) {
	t.Setenv(DefaultTokenEnv, secretToken)
	srv, seen := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	c := NewProw(nil, srv.Client())
	obj, err := c.Open(context.Background(), testDeck(srv), "logs/j/1/build-log.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	obj.Body.Close()
	if got := (*seen)[0]; got != "" {
		t.Errorf("public deck got Authorization %q", got)
	}
}

func TestProwAuth_MissingToken(t *testing.T) {
	t.Setenv(testTokenEnv, "")
	srv, seen := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	_, err := NewProw(nil, srv.Client()).Open(context.Background(), privateDeck(srv), "logs/j/1/build-log.txt")
	var authErr *AuthError
	if !errors.As(err, &authErr) || authErr.Rejected {
		t.Fatalf("expected a missing-token AuthError, got %v", err)
	}
	if !strings.Contains(err.Error(), testTokenEnv) {
		t.Errorf("error should name the variable: %v", err)
	}
	if len(*seen) != 0 {
		t.Error("no request should be sent without a token")
	}
}

func TestProwAuth_RejectedToken(t *testing.T) {
	t.Setenv(testTokenEnv, secretToken)
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv, _ := authServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "forbidden: "+r.Header.Get("Authorization"), status)
		})
		_, err := NewProw(nil, srv.Client()).Open(context.Background(), privateDeck(srv), "logs/j/1/build-log.txt")
		var authErr *AuthError
		if !errors.As(err, &authErr) || !authErr.Rejected {
			t.Fatalf("status %d: expected a rejected-token AuthError, got %v", status, err)
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Errorf("error leaks the token: %v", err)
		}
	}
}

func TestProwAuth_NotFoundIsNotAnAuthError(t *testing.T) {
	t.Setenv(testTokenEnv, secretToken)
	srv, _ := authServer(t, http.NotFound)
	_, err := NewProw(nil, srv.Client()).Open(context.Background(), privateDeck(srv), "logs/j/1/missing")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
		t.Fatalf("expected a 404 HTTPError, got %v", err)
	}
}

func TestProwAuth_RedirectToOtherHostDropsToken(t *testing.T) {
	t.Setenv(testTokenEnv, secretToken)
	other, otherSeen := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "<html>login</html>")
	})
	// 127.0.0.1 and localhost are different hosts for the same listener,
	// so the redirect leaves the deck's hosts.
	otherURL := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv, _ := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherURL+"/oauth/start", http.StatusFound)
	})
	_, err := NewProw(nil, srv.Client()).Open(context.Background(), privateDeck(srv), "logs/j/1/build-log.txt")
	if len(*otherSeen) != 0 {
		t.Errorf("redirect off the deck was followed: %v", *otherSeen)
	}
	var authErr *AuthError
	if !errors.As(err, &authErr) || !authErr.Rejected {
		t.Errorf("a redirect off the deck should be reported as a rejected token, got %v", err)
	}
}

func TestProwAuth_RedirectToExtraHostIsAllowed(t *testing.T) {
	t.Setenv(testTokenEnv, secretToken)
	storage, storageSeen := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "log line")
	})
	// The test certificate covers *.example.com, so the storage host gets a
	// name of its own that the client dials to the storage listener.
	storageURL := strings.Replace(storage.URL, "127.0.0.1", "storage.example.com", 1)
	srv, _ := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storageURL+r.URL.Path, http.StatusMovedPermanently)
	})
	hc := dialAs(srv.Client(), "storage.example.com", storage)
	d := privateDeck(srv)
	d.ExtraHosts = []string{strings.TrimPrefix(storageURL, "https://")}
	obj, err := NewProw(nil, hc).Open(context.Background(), d, "logs/j/1/build-log.txt")
	if err != nil {
		t.Fatalf("redirect to an extra host of the deck should work: %v", err)
	}
	obj.Body.Close()
	if got := (*storageSeen)[0]; got != "" {
		t.Errorf("token forwarded to the extra host: %q", got)
	}
}

// dialAs returns a copy of c that connects to target for host name. The
// test certificate covers *.example.com, so a test server can stand in for
// a second host of a deck.
func dialAs(c *http.Client, name string, target *httptest.Server) *http.Client {
	tr := c.Transport.(*http.Transport).Clone()
	addr := strings.TrimPrefix(target.URL, "https://")
	tr.DialContext = func(ctx context.Context, network, a string) (net.Conn, error) {
		if strings.HasPrefix(a, name+":") {
			a = addr
		}
		return (&net.Dialer{}).DialContext(ctx, network, a)
	}
	out := *c
	out.Transport = tr
	return &out
}

func TestProwAuth_RedirectBetweenDeckHostsKeepsToken(t *testing.T) {
	// The deck redirects to its gcsweb host. Go drops Authorization on a
	// redirect to another host name, so the client must set it again.
	t.Setenv(testTokenEnv, secretToken)
	gcsweb, gcswebSeen := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, jobHistoryPage)
	})
	gcswebURL := strings.Replace(gcsweb.URL, "127.0.0.1", "gcsweb.example.com", 1)
	deckSrv, _ := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, gcswebURL+r.URL.Path, http.StatusFound)
	})
	d := privateDeck(deckSrv)
	d.GCSWebURL = gcswebURL
	c := NewProw(nil, dialAs(deckSrv.Client(), "gcsweb.example.com", gcsweb))
	if _, err := c.JobHistory(context.Background(), d, "logs", "j", ""); err != nil {
		t.Fatalf("JobHistory: %v", err)
	}
	if len(*gcswebSeen) != 1 || (*gcswebSeen)[0] != "Bearer "+secretToken {
		t.Errorf("token not sent to the deck's gcsweb host after the redirect: %q", *gcswebSeen)
	}
}

func TestProwAuth_PlainHTTPDeckGetsNoToken(t *testing.T) {
	// A token deck built in code with an http URL: the request must fail
	// before anything, least of all the token, goes over the wire.
	t.Setenv(testTokenEnv, secretToken)
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	_, err := NewProw(nil, srv.Client()).Open(context.Background(), privateDeck(srv), "logs/j/1/build-log.txt")
	if err == nil || !strings.Contains(err.Error(), "needs an https URL") {
		t.Errorf("expected an https error, got %v", err)
	}
	if requests != 0 {
		t.Errorf("%d requests reached the plain http deck", requests)
	}
}

func TestProwAuth_JobHistoryAndList(t *testing.T) {
	t.Setenv(testTokenEnv, secretToken)
	srv, seen := authServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/job-history/"):
			io.WriteString(w, jobHistoryPage)
		default:
			io.WriteString(w, listingPage("bkt", "logs/j/1/",
				listingRowHTML("bkt", "logs/j/1/build-log.txt", "file", "build-log.txt", "1", "-")))
		}
	})
	c := NewProw(nil, srv.Client())
	d := privateDeck(srv)
	if _, err := c.JobHistory(context.Background(), d, "logs", "j", ""); err != nil {
		t.Fatalf("JobHistory: %v", err)
	}
	if _, err := c.List(context.Background(), d, "logs/j/1/"); err != nil {
		t.Fatalf("List: %v", err)
	}
	for i, h := range *seen {
		if h != "Bearer "+secretToken {
			t.Errorf("request %d Authorization = %q", i, h)
		}
	}
}

func TestParseDecks(t *testing.T) {
	decks, err := ParseDecks(`[{"name":"other","deck_url":"https://deck.example","gcsweb_url":"https://gcsweb.example","buckets":["b"],"token_env":"OTHER_TOKEN"}]`)
	if err != nil {
		t.Fatalf("ParseDecks: %v", err)
	}
	if len(decks) != 1 || decks[0].TokenEnv != "OTHER_TOKEN" || decks[0].Bucket() != "b" {
		t.Errorf("unexpected decks: %+v", decks)
	}
	for name, in := range map[string]string{
		"not json":  `{`,
		"no name":   `[{"deck_url":"https://d","gcsweb_url":"https://g","buckets":["b"]}]`,
		"no bucket": `[{"name":"x","deck_url":"https://d","gcsweb_url":"https://g"}]`,
		"http deck": `[{"name":"x","deck_url":"http://d","gcsweb_url":"https://g","buckets":["b"]}]`,
		"no gcsweb": `[{"name":"x","deck_url":"https://d","buckets":["b"]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseDecks(in); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestMergeDecks(t *testing.T) {
	merged := MergeDecks(DefaultDecks, []Deck{
		{Name: "qe-private", DeckURL: "https://d", GCSWebURL: "https://g", Buckets: []string{"x"}},
		{Name: "new", DeckURL: "https://n", GCSWebURL: "https://ng", Buckets: []string{"y"}},
	})
	if len(merged) != len(DefaultDecks)+1 {
		t.Fatalf("got %d decks", len(merged))
	}
	if d, _ := DeckByName(merged, "qe-private"); d.Bucket() != "x" {
		t.Errorf("qe-private not replaced: %+v", d)
	}
	if d, _ := DeckByName(DefaultDecks, "qe-private"); d.Bucket() != "qe-private-deck" {
		t.Error("MergeDecks modified its input")
	}
}

func TestParseRunURL_PrivateDeck(t *testing.T) {
	const run = "qe-private-deck/pr-logs/pull/openshift_release/87540/rehearse-87540-pull-ci-x/2113466804234883072"
	for name, u := range map[string]string{
		"deck":              "https://qe-private-deck-ci.apps.master.ci.devcluster.openshift.com/view/gs/" + run,
		"gcsweb":            "https://gcsweb-qe-private-deck-ci.apps.master.ci.devcluster.openshift.com/gcs/" + run + "/",
		"old app.ci deck":   "https://qe-private-deck-ci.apps.ci.l2s4.p1.openshiftapps.com/view/gs/" + run,
		"old app.ci gcsweb": "https://gcsweb-qe-private-deck-ci.apps.ci.l2s4.p1.openshiftapps.com/gcs/" + run + "/build-log.txt",
	} {
		t.Run(name, func(t *testing.T) {
			ref, err := ParseRunURL(DefaultDecks, u)
			if err != nil {
				t.Fatalf("ParseRunURL: %v", err)
			}
			if ref.Deck.Name != "qe-private" || ref.PR != "87540" || ref.Job != "rehearse-87540-pull-ci-x" {
				t.Errorf("unexpected ref: %+v", ref)
			}
			// Runs are read from the current hosts, whatever host the link names.
			if got := ref.ObjectURL("build-log.txt"); got != "https://gcsweb-qe-private-deck-ci.apps.master.ci.devcluster.openshift.com/gcs/"+run+"/build-log.txt" {
				t.Errorf("ObjectURL = %q", got)
			}
			if got := ref.SpyglassURL(); got != "https://qe-private-deck-ci.apps.master.ci.devcluster.openshift.com/view/gs/"+run {
				t.Errorf("SpyglassURL = %q", got)
			}
		})
	}
	if _, err := ParseRunURL(DefaultDecks, "https://prow.ci.openshift.org/view/gs/qe-private-deck/logs/j/1"); err == nil {
		t.Error("the private bucket must not resolve through the public deck host")
	}
}

func TestDefaultDecks_TokenOnlyForCurrentHosts(t *testing.T) {
	for _, d := range DefaultDecks {
		if d.TokenEnv == "" {
			continue
		}
		for _, h := range d.authHosts() {
			if strings.Contains(h, ".apps.ci.l2s4.p1.openshiftapps.com") {
				t.Errorf("deck %q sends its token to the old app.ci host %s", d.Name, h)
			}
			if containsHost(d.ExtraHosts, h) {
				t.Errorf("deck %q: %s is both a token host and an extra host", d.Name, h)
			}
		}
	}
}

func TestAuthError_NamesTheDeckHost(t *testing.T) {
	d, err := DeckByName(DefaultDecks, "qe-private")
	if err != nil {
		t.Fatal(err)
	}
	for _, rejected := range []bool{false, true} {
		msg := d.authError(rejected).Error()
		if !strings.Contains(msg, "qe-private-deck-ci.apps.master.ci.devcluster.openshift.com") || !strings.Contains(msg, DefaultTokenEnv) {
			t.Errorf("rejected=%v: message should name the deck host and the variable: %s", rejected, msg)
		}
		if rejected && !strings.Contains(msg, "another cluster") {
			t.Errorf("a rejected token may belong to another cluster; the message should say so: %s", msg)
		}
	}
	if msg := (&AuthError{Deck: "x", TokenEnv: "T"}).Error(); !strings.Contains(msg, "the cluster that serves the deck") {
		t.Errorf("message without a host: %s", msg)
	}
}
