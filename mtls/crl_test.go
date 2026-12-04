package mtls

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// crlCA returns a CA named name allowed to sign CRLs, as the sub CA of another PKI is: the CA of
// a bundle is not, nobody holding its key to sign one anyway.
func crlCA(t *testing.T, name string) credential {
	t.Helper()
	ca, err := create(&x509.Certificate{
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// crlSide returns the side of role named name, issued by ca, its certificate naming points as its
// CRL distribution points, checked as Load checks a side.
func crlSide(t *testing.T, ca credential, role Role, name string, points ...string) *Side {
	t.Helper()
	c, err := create(&x509.Certificate{
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{role.usage()},
		CRLDistributionPoints: points,
	}, &ca)
	if err != nil {
		t.Fatal(err)
	}
	side, err := checkSide(role, ca.cert, c.cert, c.key, sideLabels{ca: "ca.crt", cert: "cert", key: "key"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return side
}

// crlOf returns the CRL of ca in DER, valid from an hour ago for validity, revoking the
// certificates of serials, with extra extensions, and extra on each entry.
func crlOf(t *testing.T, ca credential, validity time.Duration, serials []*big.Int, extra, entryExtra []pkix.Extension) []byte {
	t.Helper()
	thisUpdate := time.Now().Add(-time.Hour)
	entries := make([]x509.RevocationListEntry, 0, len(serials))
	for _, serial := range serials {
		entries = append(entries, x509.RevocationListEntry{SerialNumber: serial, RevocationTime: thisUpdate,
			ExtraExtensions: entryExtra})
	}
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:                    big.NewInt(1),
		ThisUpdate:                thisUpdate,
		NextUpdate:                thisUpdate.Add(validity),
		RevokedCertificateEntries: entries,
		ExtraExtensions:           extra,
	}, ca.cert, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// TestParseCRL guards the checks of a CRL: DER or PEM, issued and signed by the CA, refused when
// partial, delta or indirect (a critical extension Go does not read, which would leave revoked
// certificates out), stale, or without a next update; and what it revokes.
func TestParseCRL(t *testing.T) {
	ca := crlCA(t, "t")
	alice, bob := crlSide(t, ca, Client, "alice"), crlSide(t, ca, Client, "bob")
	day := 24 * time.Hour
	valid := crlOf(t, ca, day, []*big.Int{alice.Certificate.Leaf.SerialNumber}, nil, nil)
	pemCRL := pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: valid})
	critical := func(oid asn1.ObjectIdentifier) []pkix.Extension {
		return []pkix.Extension{{Id: oid, Critical: true, Value: []byte{0x30, 0x00}}}
	}

	for _, data := range [][]byte{valid, pemCRL} {
		crl, err := parseCRL(data, ca.cert, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !crl.Revokes(alice.Certificate.Leaf) || crl.Revokes(bob.Certificate.Leaf) || crl.Len() != 1 {
			t.Errorf("expected alice revoked, bob not, got alice %v, bob %v, %d revoked",
				crl.Revokes(alice.Certificate.Leaf), crl.Revokes(bob.Certificate.Leaf), crl.Len())
		}
	}

	for _, tc := range []struct {
		name    string
		data    []byte
		at      time.Time
		message string
	}{
		{"not a CRL", []byte("not a CRL"), time.Now(), "x509"},
		{"PEM certificate", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), time.Now(),
			"not a PEM X509 CRL"},
		// same name, another key
		{"CA of another bundle", crlOf(t, crlCA(t, "t"), day, nil, nil, nil), time.Now(), "not signed by the CA"},
		{"CA of another name", crlOf(t, crlCA(t, "u"), day, nil, nil, nil), time.Now(), "not issued by the CA"},
		{"partial", crlOf(t, ca, day, nil, critical(asn1.ObjectIdentifier{2, 5, 29, 28}), nil), time.Now(),
			"critical extension 2.5.29.28"},
		{"delta", crlOf(t, ca, day, nil, critical(asn1.ObjectIdentifier{2, 5, 29, 27}), nil), time.Now(),
			"critical extension 2.5.29.27"},
		{"indirect", crlOf(t, ca, day, []*big.Int{big.NewInt(1)}, nil, critical(asn1.ObjectIdentifier{2, 5, 29, 29})),
			time.Now(), "critical extension 2.5.29.29 of an entry"},
		{"stale", valid, time.Now().Add(day), "stale since"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseCRL(tc.data, ca.cert, tc.at); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("expected an error telling %q, got %v", tc.message, err)
			}
		})
	}

	// Go writes no CRL without a next update, but reads one
	t.Run("no next update", func(t *testing.T) {
		list, err := x509.ParseRevocationList(valid)
		if err != nil {
			t.Fatal(err)
		}
		list.NextUpdate = time.Time{}
		if _, err = checkCRL(list, ca.cert, time.Now()); err == nil || !strings.Contains(err.Error(), "no next update") {
			t.Errorf("expected an error telling no next update, got %v", err)
		}
	})

	// critical extensions Go reads are accepted, as real PKIs mark them
	t.Run("critical extensions Go reads", func(t *testing.T) {
		number, err := asn1.Marshal(big.NewInt(2))
		if err != nil {
			t.Fatal(err)
		}
		crl := crlOf(t, ca, day, nil, []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 20}, Critical: true, Value: number}}, nil)
		if _, err = parseCRL(crl, ca.cert, time.Now()); err != nil {
			t.Errorf("expected a critical CRL number to be accepted, got %v", err)
		}
	})
}

// TestCRLURL guards where the CRL of a side is fetched from: the first distribution point of its
// certificate over https, else the first over http, whatever their order, none when it names
// none, and a load refused (ErrCRL, the last check) when none is over HTTP: the CA revokes, rat
// could not tell what.
func TestCRLURL(t *testing.T) {
	ca := crlCA(t, "t")
	for _, tc := range []struct {
		name     string
		points   []string
		expected string
	}{
		{"none", nil, ""},
		{"http", []string{"http://pki.example/t.crl"}, "http://pki.example/t.crl"},
		{"https", []string{"https://pki.example/t.crl"}, "https://pki.example/t.crl"},
		{"LDAP first", []string{"ldap:///CN=t,CN=CDP?certificateRevocationList", "http://pki.example/t.crl"},
			"http://pki.example/t.crl"},
		// over http, a side holding no CRL yet takes an older one handed to it
		{"http first", []string{"http://pki.example/t.crl", "https://pki.example/t.crl"}, "https://pki.example/t.crl"},
		{"two over http", []string{"http://a.example/t.crl", "http://b.example/t.crl"}, "http://a.example/t.crl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if address := crlSide(t, ca, Server, "t", tc.points...).CRLURL(); address != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, address)
			}
		})
	}

	c, err := create(&x509.Certificate{
		Subject: pkix.Name{CommonName: "alice"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		CRLDistributionPoints: []string{"ldap:///CN=t,CN=CDP?certificateRevocationList"},
	}, &ca)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "side")
	if err = writeSide(dir, ca.cert, c, Client); err != nil {
		t.Fatal(err)
	}
	if _, err = load(dir, time.Now()); !errors.Is(err, ErrCRL) || checkOf(err) != len(Checks())-1 {
		t.Errorf("LDAP only: expected ErrCRL, the last check, got %v", err)
	}
}

// TestCRLTimeout guards that a fetch ends with the context of the check: a PKI that does not
// answer fails the request rather than hanging it.
func TestCRLTimeout(t *testing.T) {
	ca := crlCA(t, "t")
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	ratd := crlSide(t, ca, Server, "t", server.URL+"/t.crl")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := ratd.CheckRevoked(ctx, crlSide(t, ca, Client, "alice").Certificate.Leaf); !errors.Is(err, ErrCRL) {
		t.Errorf("expected ErrCRL, got %v", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("expected the check to end with its context, waited %s", waited)
	}
}

// TestCRLEventsReentrant guards that an event may check the side again: they are told outside the
// locks of its CRL, so that a holder reacting to a failure, by retrying, does not deadlock.
func TestCRLEventsReentrant(t *testing.T) {
	ca := crlCA(t, "t")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	ratd := crlSide(t, ca, Server, "t", server.URL+"/t.crl")
	deadline := time.After(5 * time.Second)
	done := make(chan error, 1)
	reentered := false
	ratd.OnCRL(CRLEvents{Failed: func(error, *CRL) {
		if reentered {
			return
		}
		reentered = true
		_, err := ratd.CRL(context.Background())
		done <- err
	}})
	first := make(chan error, 1)
	go func() {
		_, err := ratd.CRL(context.Background())
		first <- err
	}()
	select {
	case err := <-first:
		if !errors.Is(err, ErrCRL) {
			t.Fatalf("expected ErrCRL, got %v", err)
		}
	case <-deadline:
		t.Fatal("an event checking the side again deadlocked")
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrCRL) {
			t.Errorf("reentrant check: expected ErrCRL, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reentrant check never returned")
	}
}

// TestSideCRL guards the CRL a side holds: none without a distribution point; fetched when first
// needed, kept while valid, fetched again once stale; ErrRevoked when it revokes the side itself
// or a peer (CheckRevoked); ErrCRL when it can not be had (an HTTP error, a body over the bound, a
// server down), no peer being accepted then.
func TestSideCRL(t *testing.T) {
	ca := crlCA(t, "t")
	var body []byte
	status, fetches := http.StatusOK, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	defer server.Close()
	ctx := context.Background()
	ratd := crlSide(t, ca, Server, "t", server.URL+"/t.crl")
	alice, bob := crlSide(t, ca, Client, "alice"), crlSide(t, ca, Client, "bob")

	if crl, err := crlSide(t, ca, Server, "t").CRL(ctx); crl != nil || err != nil {
		t.Errorf("no distribution point: expected no CRL and no error, got %v and %v", crl, err)
	}

	body = crlOf(t, ca, 24*time.Hour, []*big.Int{bob.Certificate.Leaf.SerialNumber}, nil, nil)
	for range 2 {
		crl, err := ratd.CRL(ctx)
		if err != nil || crl.Address != server.URL+"/t.crl" || crl.Len() != 1 {
			t.Errorf("expected the CRL of %s, revoking one certificate, got %+v and %v", server.URL, crl, err)
		}
	}
	if fetches != 1 {
		t.Errorf("expected the CRL fetched once, while valid, got %d fetches", fetches)
	}
	if err := ratd.CheckRevoked(ctx, alice.Certificate.Leaf); err != nil {
		t.Errorf("alice: expected no error, got %v", err)
	}
	if err := ratd.CheckRevoked(ctx, bob.Certificate.Leaf); !errors.Is(err, ErrRevoked) {
		t.Errorf("bob: expected ErrRevoked, got %v", err)
	}

	ratd.revocation.mu.Lock()
	ratd.revocation.crl.NextUpdate = time.Now().Add(-time.Second)
	ratd.revocation.mu.Unlock()
	body = crlOf(t, ca, 24*time.Hour, []*big.Int{ratd.Certificate.Leaf.SerialNumber}, nil, nil)
	if _, err := ratd.CRL(ctx); !errors.Is(err, ErrRevoked) || fetches != 2 {
		t.Errorf("stale, then revoking the side: expected ErrRevoked after a second fetch, got %v after %d", err, fetches)
	}
	if err := ratd.CheckRevoked(ctx, alice.Certificate.Leaf); !errors.Is(err, ErrRevoked) {
		t.Errorf("side revoked: expected ErrRevoked for alice too, got %v", err)
	}

	for _, tc := range []struct {
		name    string
		status  int
		body    []byte
		message string
	}{
		{"HTTP error", http.StatusNotFound, nil, "HTTP 404"},
		{"over the bound", http.StatusOK, make([]byte, maxCRLSize+1), "over 8 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body = tc.status, tc.body
			side := crlSide(t, ca, Server, "t", server.URL+"/t.crl")
			if err := side.CheckRevoked(ctx, alice.Certificate.Leaf); !errors.Is(err, ErrCRL) ||
				!strings.Contains(err.Error(), tc.message) {
				t.Errorf("expected ErrCRL telling %q, got %v", tc.message, err)
			}
		})
	}

	server.Close()
	if err := crlSide(t, ca, Server, "t", server.URL+"/t.crl").CheckRevoked(ctx, alice.Certificate.Leaf); !errors.Is(err, ErrCRL) {
		t.Errorf("server down: expected ErrCRL, got %v", err)
	}
}

// TestCheckRevokedTemplates guards a side whose certificate names no CRL refusing a peer whose
// certificate names one (ErrCRL): the CA revokes, the side can not check it, its certificate
// issued from another template. Nothing is fetched from the address of the peer. Without one on
// either side, as in a bundle, the peer is accepted.
func TestCheckRevokedTemplates(t *testing.T) {
	ca := crlCA(t, "t")
	fetched := false
	crlServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { fetched = true }))
	defer crlServer.Close()
	ratd := crlSide(t, ca, Server, "t")
	if err := ratd.CheckRevoked(context.Background(), crlSide(t, ca, Client, "alice").Certificate.Leaf); err != nil {
		t.Errorf("no CRL named on either side: expected no error, got %v", err)
	}
	alice := crlSide(t, ca, Client, "alice", crlServer.URL)
	if err := ratd.CheckRevoked(context.Background(), alice.Certificate.Leaf); !errors.Is(err, ErrCRL) ||
		!strings.Contains(err.Error(), "the certificate of alice names a CRL distribution point, the certificate of t none") {
		t.Errorf("CRL named by the peer only: expected ErrCRL telling it, got %v", err)
	}
	if fetched {
		t.Error("expected nothing fetched from the distribution point of the peer")
	}

	// a client whose certificate names no CRL refuses a server whose certificate names one
	serverConfig, err := ServerConfig(crlSide(t, ca, Server, "t", crlServer.URL))
	if err != nil {
		t.Fatal(err)
	}
	clientConfig, err := ClientConfig(crlSide(t, ca, Client, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	if c := connect(t, serverConfig, clientConfig); !errors.Is(c.client, ErrCRL) {
		t.Errorf("expected the client to refuse the server with ErrCRL, got %v", c.client)
	}
}

// crlAt returns the CRL of ca in DER, issued at thisUpdate, stale at nextUpdate, revoking the
// certificates of serials.
func crlAt(t *testing.T, ca credential, thisUpdate, nextUpdate time.Time, serials ...*big.Int) []byte {
	t.Helper()
	entries := make([]x509.RevocationListEntry, 0, len(serials))
	for _, serial := range serials {
		entries = append(entries, x509.RevocationListEntry{SerialNumber: serial, RevocationTime: thisUpdate})
	}
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{Number: big.NewInt(1),
		ThisUpdate: thisUpdate, NextUpdate: nextUpdate, RevokedCertificateEntries: entries}, ca.cert, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// TestCRLRefresh guards when a side fetches its CRL again, told by dates rather than durations: a
// machine asleep for days counts them, and a clock set back fetches. While the CRL held is valid,
// a check returns at once, unless a fetch is due, crlRefresh after the last fetch, crlRetry after
// a failure: it then answers once the fetch ended, with the CRL fetched, so that the first check
// after a quiet time refuses a certificate revoked meanwhile, or with the CRL held, kept when the
// fetch fails; a CRL older than the one held is refused. Without a valid CRL, every check
// fetches, and fails while it can not. Each fetch succeeding, newer or not, and each failure, is
// told to the events of the side.
func TestCRLRefresh(t *testing.T) {
	ca := crlCA(t, "t")
	var mu sync.Mutex
	var body []byte
	status, fetches := http.StatusOK, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		fetches++
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	defer server.Close()
	serve := func(s int, b []byte) {
		mu.Lock()
		defer mu.Unlock()
		status, body = s, b
	}
	fetched := func() int {
		mu.Lock()
		defer mu.Unlock()
		return fetches
	}
	start := time.Now().Round(0)
	clock := start
	defer func(now func() time.Time) { crlNow = now }(crlNow)
	crlNow = func() time.Time { return clock }

	ratd := crlSide(t, ca, Server, "t", server.URL)
	bob := crlSide(t, ca, Client, "bob")
	var news []*CRL
	var succeeded []*CRL
	var failures []error
	ratd.OnCRL(CRLEvents{
		Fetched:   func(crl *CRL) { mu.Lock(); news = append(news, crl); mu.Unlock() },
		Succeeded: func(crl *CRL) { mu.Lock(); succeeded = append(succeeded, crl); mu.Unlock() },
		Failed:    func(err error, _ *CRL) { mu.Lock(); failures = append(failures, err); mu.Unlock() },
	})
	check := func(step string, expectedFetches int, expectedErr error) {
		t.Helper()
		err := ratd.CheckRevoked(context.Background(), bob.Certificate.Leaf)
		if !errors.Is(err, expectedErr) || (expectedErr == nil) != (err == nil) || fetched() != expectedFetches {
			t.Errorf("%s: expected %v after %d fetches, got %v after %d", step, expectedErr, expectedFetches, err, fetched())
		}
	}
	week := 7 * 24 * time.Hour
	first := crlAt(t, ca, start.Add(-time.Hour), start.Add(week))
	revokingBob := crlAt(t, ca, start.Add(-time.Minute), start.Add(week), bob.Certificate.Leaf.SerialNumber)

	serve(http.StatusOK, first)
	check("first check", 1, nil)
	clock = start.Add(10 * time.Minute)
	check("within the delay", 1, nil)
	serve(http.StatusOK, revokingBob)
	clock = start.Add(16 * time.Minute)
	// the first check after the delay answers with the CRL it fetched, not with the one held
	check("delay passed", 2, ErrRevoked)
	check("new CRL held", 2, ErrRevoked)
	clock = clock.Add(3 * 24 * time.Hour)
	check("asleep for 3 days", 3, ErrRevoked)
	clock = clock.Add(-time.Hour)
	check("clock set back", 4, ErrRevoked)

	serve(http.StatusOK, first)
	clock = clock.Add(16 * time.Minute)
	check("older CRL fetched", 5, ErrRevoked)
	check("older CRL refused, the one held kept", 5, ErrRevoked)
	clock = clock.Add(30 * time.Second)
	check("failure retried after a minute, not before", 5, ErrRevoked)
	clock = clock.Add(31 * time.Second)
	check("failure retried", 6, ErrRevoked)

	serve(http.StatusInternalServerError, nil)
	clock = start.Add(week + time.Minute)
	check("stale, the PKI down", 7, ErrCRL)
	check("stale, fetched at each check", 8, ErrCRL)

	// the events of a fetch due are told once the checks waiting for it are released
	told := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(news) == 2 && len(succeeded) == 4 && len(failures) == 4
	}
	for deadline := time.Now().Add(5 * time.Second); !told() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(news) != 2 || news[1].Len() != 1 {
		t.Errorf("expected 2 new CRLs told, the second revoking bob, got %d", len(news))
	}
	if len(succeeded) != 4 {
		t.Errorf("expected 4 successful fetches told, newer or not, got %d", len(succeeded))
	}
	if len(failures) != 4 || !strings.Contains(failures[0].Error(), "before the CRL held") {
		t.Errorf("expected 4 failures told, the first refusing the older CRL, got %v", failures)
	}
}

// TestCRLConcurrentFirstFetch guards that concurrent checks before any CRL is held fetch it once,
// the others using what the first fetched: concurrent callers must not become concurrent fetches
// against the PKI.
func TestCRLConcurrentFirstFetch(t *testing.T) {
	ca := crlCA(t, "t")
	body := crlOf(t, ca, 24*time.Hour, nil, nil, nil)
	var fetches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		_, _ = w.Write(body)
	}))
	defer server.Close()
	ratd := crlSide(t, ca, Server, "t", server.URL+"/t.crl")
	alice := crlSide(t, ca, Client, "alice")
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- ratd.CheckRevoked(context.Background(), alice.Certificate.Leaf)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent check: expected no error, got %v", err)
		}
	}
	if n := fetches.Load(); n != 1 {
		t.Errorf("expected the CRL fetched once, got %d fetches", n)
	}
}

// TestCRLWaitersShareFailure guards that checks waiting on a fetch failing take its error rather
// than fetching each in turn: during an outage of the PKI, the last of N checks would otherwise
// wait for N fetches, up to crlTimeout each. A check coming after the failure fetches again.
func TestCRLWaitersShareFailure(t *testing.T) {
	ca := crlCA(t, "t")
	var fetches atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fetches.Add(1) == 1 {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	ratd := crlSide(t, ca, Server, "t", server.URL+"/t.crl")
	const checks = 5
	errs := make(chan error, checks)
	check := func() {
		_, err := ratd.CRL(context.Background())
		errs <- err
	}
	go check()
	<-started
	for range checks - 1 {
		go check()
	}
	// the others waiting on the fetch in flight
	time.Sleep(100 * time.Millisecond)
	close(release)
	for range checks {
		if err := <-errs; !errors.Is(err, ErrCRL) {
			t.Errorf("expected ErrCRL, got %v", err)
		}
	}
	// one fetch, two if a check came late, after it ended: not one per check
	if n := fetches.Load(); n > 2 {
		t.Errorf("expected the checks waiting to share the failure, got %d fetches for %d checks", n, checks)
	}
	if _, err := ratd.CRL(context.Background()); !errors.Is(err, ErrCRL) || fetches.Load() < 2 {
		t.Errorf("a check after the failure: expected a fetch of its own, got %v after %d fetches", err, fetches.Load())
	}
}

// pausedPKI serves the CRL of a side and counts its fetches, the next fetch, once paused, blocking
// until released: the checks arriving meanwhile are seen waiting for it.
type pausedPKI struct {
	server *httptest.Server
	mu     sync.Mutex
	status int
	body   []byte
	// fetches counts the fetches received, entered and release pause the next.
	fetches          int
	entered, release chan struct{}
}

// newPausedPKI returns a pausedPKI serving body.
func newPausedPKI(t *testing.T, body []byte) *pausedPKI {
	t.Helper()
	p := &pausedPKI{status: http.StatusOK, body: body}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.fetches++
		status, body, entered, release := p.status, p.body, p.entered, p.release
		p.entered, p.release = nil, nil
		p.mu.Unlock()
		if entered != nil {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(p.server.Close)
	return p
}

// serve makes the next fetches answer status and body.
func (p *pausedPKI) serve(status int, body []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status, p.body = status, body
}

// pause makes the next fetch block once entered, closing entered, until release is called, at
// the latest when the test ends.
func (p *pausedPKI) pause(t *testing.T) (entered <-chan struct{}, release func()) {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	p.mu.Lock()
	p.entered, p.release = in, out
	p.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { close(out) }) }
	t.Cleanup(release)
	return in, release
}

// fetched returns the number of fetches received.
func (p *pausedPKI) fetched() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fetches
}

// refreshDue returns ratd, issued by ca, holding a CRL issued an hour ago and fetched from pki,
// whose next fetch is due: crlNow moved past crlRefresh, until the test ends. bob is a client of
// ca, which the CRL held does not revoke.
func refreshDue(t *testing.T) (ratd, bob *Side, pki *pausedPKI, ca credential) {
	t.Helper()
	ratd, bob, pki, ca, _ = refreshDueAt(t)
	return ratd, bob, pki, ca
}

// refreshDueAt is refreshDue, returning as well the date crlNow tells, for a test to move it
// while checks wait: the CRL held is valid for a week from its first value.
func refreshDueAt(t *testing.T) (ratd, bob *Side, pki *pausedPKI, ca credential, clock *atomic.Pointer[time.Time]) {
	t.Helper()
	ca = crlCA(t, "t")
	start := time.Now().Round(0)
	clock = new(atomic.Pointer[time.Time])
	clock.Store(&start)
	now := crlNow
	t.Cleanup(func() { crlNow = now })
	crlNow = func() time.Time { return *clock.Load() }
	pki = newPausedPKI(t, crlAt(t, ca, start.Add(-time.Hour), start.Add(7*24*time.Hour)))
	ratd = crlSide(t, ca, Server, "t", pki.server.URL)
	bob = crlSide(t, ca, Client, "bob")
	if _, err := ratd.CRL(context.Background()); err != nil || pki.fetched() != 1 {
		t.Fatalf("first fetch: expected a CRL after one fetch, got %v after %d", err, pki.fetched())
	}
	later := start.Add(crlRefresh + time.Minute)
	clock.Store(&later)
	return ratd, bob, pki, ca, clock
}

// checksWaiting starts n checks of bob by ratd, once entered tells the fetch they wait for is in
// flight, and returns their results, none of which comes while the fetch is held.
func checksWaiting(t *testing.T, ratd, bob *Side, n int, entered <-chan struct{}) <-chan error {
	t.Helper()
	results := make(chan error, n)
	for range n {
		go func() { results <- ratd.CheckRevoked(context.Background(), bob.Certificate.Leaf) }()
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no fetch started by the checks")
	}
	// a bounded moment for the checks to reach the wait, none returning meanwhile
	select {
	case err := <-results:
		t.Fatalf("a check answered before the fetch due ended, with %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	return results
}

// collect returns the n results of results, failing the test when one does not come.
func collect(t *testing.T, results <-chan error, n int) []error {
	t.Helper()
	errs := make([]error, 0, n)
	for range n {
		select {
		case err := <-results:
			errs = append(errs, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("%d checks of %d never answered once the fetch ended", n-len(errs), n)
		}
	}
	return errs
}

// TestCRLRefreshWaiters guards that checks finding a fetch due, or in flight, all wait for it,
// one fetch serving them all, and answer with the CRL it fetched: none passes a certificate the
// new CRL revokes while the fetch runs.
func TestCRLRefreshWaiters(t *testing.T) {
	ratd, bob, pki, ca := refreshDue(t)
	now := crlNow()
	pki.serve(http.StatusOK, crlAt(t, ca, now.Add(-time.Minute), now.Add(7*24*time.Hour),
		bob.Certificate.Leaf.SerialNumber))
	entered, release := pki.pause(t)
	const checks = 5
	results := checksWaiting(t, ratd, bob, checks, entered)
	release()
	for _, err := range collect(t, results, checks) {
		if !errors.Is(err, ErrRevoked) {
			t.Errorf("expected ErrRevoked, from the CRL fetched, got %v", err)
		}
	}
	if n := pki.fetched(); n != 2 {
		t.Errorf("expected one fetch for all the checks waiting, got %d fetches after the first", n-1)
	}
}

// TestCRLRefreshFailing guards that checks waiting for a fetch due that fails, the PKI erring or
// serving a CRL older than the one held, answer with the CRL held, once the fetch ended only,
// and that the failure is told once, not once per check.
func TestCRLRefreshFailing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(t *testing.T, ca credential, bob *Side) (int, []byte)
	}{
		{"HTTP error", func(*testing.T, credential, *Side) (int, []byte) {
			return http.StatusInternalServerError, nil
		}},
		{"older CRL", func(t *testing.T, ca credential, bob *Side) (int, []byte) {
			now := crlNow()
			return http.StatusOK, crlAt(t, ca, now.Add(-2*time.Hour), now.Add(7*24*time.Hour),
				bob.Certificate.Leaf.SerialNumber)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ratd, bob, pki, ca := refreshDue(t)
			failures := make(chan error, 16)
			ratd.OnCRL(CRLEvents{Failed: func(err error, _ *CRL) { failures <- err }})
			pki.serve(tc.serve(t, ca, bob))
			entered, release := pki.pause(t)
			const checks = 5
			results := checksWaiting(t, ratd, bob, checks, entered)
			release()
			for _, err := range collect(t, results, checks) {
				if err != nil {
					t.Errorf("expected bob accepted by the CRL held, got %v", err)
				}
			}
			select {
			case <-failures:
			case <-time.After(5 * time.Second):
				t.Fatal("the failure was never told")
			}
			if n := pki.fetched(); n != 2 || len(failures) != 0 {
				t.Errorf("expected the failure of one fetch told once, got %d more after %d fetches",
					len(failures), n-1)
			}
		})
	}
}

// TestCRLRefreshStaleMeanwhile guards a check waiting for a fetch due that fails, the CRL held
// going stale while it waits: the CRL kept is no longer valid, so the check accepts nothing with
// it and fetches as any check without a valid CRL, failing as that fetch does.
func TestCRLRefreshStaleMeanwhile(t *testing.T) {
	ratd, bob, pki, _, clock := refreshDueAt(t)
	pki.serve(http.StatusInternalServerError, nil)
	entered, release := pki.pause(t)
	results := checksWaiting(t, ratd, bob, 1, entered)
	stale := crlNow().Add(8 * 24 * time.Hour)
	clock.Store(&stale)
	release()
	if err := collect(t, results, 1)[0]; !errors.Is(err, ErrCRL) {
		t.Errorf("expected ErrCRL, the CRL kept being stale and the PKI failing, got %v", err)
	}
	if n := pki.fetched(); n != 3 {
		t.Errorf("expected the fetch due, then one of the check for lack of a valid CRL, got %d "+
			"fetches after the first", n-1)
	}
}

// TestCRLRefreshOtherFetchLeft guards that the checks waiting for a fetch due are released by that
// fetch alone, never by the fetch of a check lacking a valid CRL, which runs under the context of
// that check: such a check leaving, its fetch fails, and the CRL held would answer those waiting,
// then every check until the fetch due ended. The two fetches meet with the clock set back while
// the first runs: the CRL held stale, a check fetches; the clock back, the CRL is valid again, a
// fetch due, which waits for the first to end.
func TestCRLRefreshOtherFetchLeft(t *testing.T) {
	ratd, bob, pki, ca, clock := refreshDueAt(t)
	due := crlNow()
	pki.serve(http.StatusOK, crlAt(t, ca, due.Add(-time.Minute), due.Add(7*24*time.Hour),
		bob.Certificate.Leaf.SerialNumber))
	stale := due.Add(8 * 24 * time.Hour)
	clock.Store(&stale)
	enteredOther, _ := pki.pause(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	other := make(chan error, 1)
	go func() { other <- ratd.CheckRevoked(ctx, bob.Certificate.Leaf) }()
	select {
	case <-enteredOther:
	case <-time.After(5 * time.Second):
		t.Fatal("no fetch started by the check lacking a valid CRL")
	}
	// the clock back: the next fetch is the fetch due, held behind the first
	enteredDue, releaseDue := pki.pause(t)
	clock.Store(&due)
	results := make(chan error, 1)
	go func() { results <- ratd.CheckRevoked(context.Background(), bob.Certificate.Leaf) }()
	// the check found the fetch due and started it, before the other leaves: coming after, it
	// would find the failure of the other recorded, and no fetch due
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		ratd.revocation.mu.Lock()
		started := ratd.revocation.refreshed != nil
		ratd.revocation.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no fetch due started by the check")
		}
	}
	cancel()
	// its fetch failed: what it answers, the CRL held being valid again, is not the matter here
	collect(t, other, 1)
	select {
	case <-enteredDue:
	case <-time.After(5 * time.Second):
		t.Fatal("the fetch due never ran, the other ended")
	}
	select {
	case err := <-results:
		t.Fatalf("a check answered as another fetch failed, before the fetch due ended, with %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseDue()
	if err := collect(t, results, 1)[0]; !errors.Is(err, ErrRevoked) {
		t.Errorf("expected ErrRevoked, from the CRL the fetch due fetched, got %v", err)
	}
}

// TestCRLRefreshEventsReentrant guards that an event of a fetch due may check the side again, the
// fetch succeeding or failing: the checks waiting for it are released where its outcome is
// recorded, before its events are told, an event otherwise waiting for the fetch telling it.
func TestCRLRefreshEventsReentrant(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ratd, bob, pki, ca := refreshDue(t)
			now := crlNow()
			pki.serve(status, crlAt(t, ca, now.Add(-time.Minute), now.Add(7*24*time.Hour)))
			again := make(chan error, 3)
			check := func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, err := ratd.CRL(ctx)
				again <- err
			}
			ratd.OnCRL(CRLEvents{
				Fetched:   func(*CRL) { check() },
				Succeeded: func(*CRL) { check() },
				Failed:    func(error, *CRL) { check() },
			})
			if err := ratd.CheckRevoked(context.Background(), bob.Certificate.Leaf); err != nil {
				t.Errorf("expected bob accepted, got %v", err)
			}
			// a newer CRL is told twice (Fetched, Succeeded), a failure once
			events := 2
			if status != http.StatusOK {
				events = 1
			}
			for _, err := range collect(t, again, events) {
				if err != nil {
					t.Errorf("an event checking the side again: expected its CRL, got %v", err)
				}
			}
			if n := pki.fetched(); n != 2 {
				t.Errorf("expected the checks of the events answered with the CRL held, got %d "+
					"fetches after the first", n-1)
			}
		})
	}
}

// TestCRLRefreshCheckLeaves guards that a check whose context ends while it waits for a fetch due
// returns at once, accepting nothing, with ErrCRL and the cause of its context, and that the fetch
// is not cut by it: if it were, its failure recorded, the CRL held would keep answering for
// crlRetry, a revoked client passing by canceling its own request.
func TestCRLRefreshCheckLeaves(t *testing.T) {
	ratd, bob, pki, ca := refreshDue(t)
	now := crlNow()
	pki.serve(http.StatusOK, crlAt(t, ca, now.Add(-time.Minute), now.Add(7*24*time.Hour),
		bob.Certificate.Leaf.SerialNumber))
	entered, release := pki.pause(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- ratd.CheckRevoked(ctx, bob.Certificate.Leaf) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no fetch started by the check")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, ErrCRL) || !errors.Is(err, context.Canceled) ||
			!strings.Contains(err.Error(), pki.server.URL) {
			t.Errorf("expected ErrCRL, context.Canceled and the address of the CRL, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the check did not return when its context ended")
	}
	release()
	// the fetch, still in flight or ended, revokes bob
	result = make(chan error, 1)
	go func() { result <- ratd.CheckRevoked(context.Background(), bob.Certificate.Leaf) }()
	select {
	case err := <-result:
		if !errors.Is(err, ErrRevoked) {
			t.Errorf("a later check: expected ErrRevoked, from the fetch the first left, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a later check never answered")
	}
	if n := pki.fetched(); n != 2 {
		t.Errorf("expected the fetch the first check left to serve the later one, got %d fetches "+
			"after the first", n-1)
	}
}

// TestLoadCRLSign guards that loading refuses a certificate naming a CRL its CA may not sign (no
// cRLSign key usage), the last check (ErrCRL): Go only checks it when checking the CRL, ratd then
// refusing to start with the CRL "not signed by the CA", where rat-tool bundle inspect told
// nothing. A CA carrying no key usage may sign anything, as Go takes it.
func TestLoadCRLSign(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name     string
		usage    x509.KeyUsage
		expected error
	}{
		{"CA signing certificates only", x509.KeyUsageCertSign, ErrCRL},
		{"CA signing CRLs too", x509.KeyUsageCertSign | x509.KeyUsageCRLSign, nil},
		{"CA carrying no key usage", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca, err := create(&x509.Certificate{
				Subject: pkix.Name{CommonName: "t"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
				IsCA: true, BasicConstraintsValid: true, KeyUsage: tc.usage, MaxPathLenZero: true,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			alice, err := create(&x509.Certificate{
				Subject: pkix.Name{CommonName: "alice"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
				BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
				ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
				CRLDistributionPoints: []string{"http://pki.example/t.crl"},
			}, &ca)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(t.TempDir(), "alice")
			if err = writeSide(dir, ca.cert, alice, Client); err != nil {
				t.Fatal(err)
			}
			_, err = load(dir, now)
			if !errors.Is(err, tc.expected) || (tc.expected == nil) != (err == nil) {
				t.Fatalf("expected %v, got %v", tc.expected, err)
			}
			if err != nil && (checkOf(err) != len(Checks())-1 || !strings.Contains(err.Error(), "no cRLSign key usage")) {
				t.Errorf("expected the last check, telling cRLSign, got %v", err)
			}
		})
	}
}
