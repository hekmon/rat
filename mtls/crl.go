package mtls

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"
)

var (
	// ErrCRL is returned when no valid CRL of the CA of a side can be had: its certificate names
	// distribution points none of which is over HTTP, or the CRL could not be fetched, is refused,
	// or is stale. It is also returned to a check leaving while it waits for a fetch due, the CRL
	// held valid: none it may answer with could be had in its time.
	ErrCRL = errors.New("no valid CRL of the CA")
	// ErrRevoked is returned for a certificate the CRL of its CA revokes.
	ErrRevoked = errors.New("certificate revoked")
)

// maxCRLSize bounds a CRL fetched: a CA dedicated to rat revokes a handful of certificates, and a
// server answering endlessly must not exhaust the memory of ratd.
const maxCRLSize = 8 << 20

// crlTimeout bounds a fetch, from the connection to the last byte.
const crlTimeout = 10 * time.Second

// crlClient fetches CRLs, through the proxy of the environment, as http.DefaultTransport does.
var crlClient = &http.Client{Timeout: crlTimeout}

// The extensions of a CRL, and of its entries, that a CRL checked may carry as critical: those Go
// reads. Go does not refuse the others, which a critical mark means the CRL can not be understood
// without: a partial CRL (issuing distribution point), a delta CRL, an indirect CRL (certificate
// issuer of an entry). Read as complete, they would leave revoked certificates out.
var (
	criticalCRLExtensions = []asn1.ObjectIdentifier{
		{2, 5, 29, 20}, // CRL number
		{2, 5, 29, 35}, // authority key identifier
	}
	criticalEntryExtensions = []asn1.ObjectIdentifier{
		{2, 5, 29, 21}, // reason code
	}
)

// crlAddress returns the address the CRL of the CA of cert is fetched from: the first
// distribution point of cert over https, else the first over http, every certificate of the CA
// naming the same CRL. https first, whatever the order of the certificate: over http, a side
// holding no CRL yet takes an older one someone on its network hands it (see Revocation in the
// README). It returns "" when cert names none: the CA revokes nothing (a bundle, a PKI issuing
// short-lived certificates). The error wraps ErrCRL for distribution points none of which is over
// HTTP (LDAP, which AD CS lists first): the CA revokes, and rat could not tell what.
func crlAddress(cert *x509.Certificate) (string, error) {
	points := cert.CRLDistributionPoints
	var plain string
	for _, point := range points {
		u, err := url.Parse(point)
		if err != nil || u.Host == "" {
			continue
		}
		switch {
		case u.Scheme == "https":
			return point, nil
		case u.Scheme == "http" && plain == "":
			plain = point
		}
	}
	if plain != "" {
		return plain, nil
	}
	if len(points) > 0 {
		return "", fmt.Errorf("%w: the certificate names no distribution point over http or https: %q", ErrCRL, points)
	}
	return "", nil
}

// crlRefresh is how long a CRL held is used before fetching it again, by the first check coming
// after, which waits for the fetch: a certificate revoked is refused within crlRefresh of the PKI
// publishing it, the time of a fetch aside, by a side left idle too, which fetches nothing
// meanwhile.
const crlRefresh = 15 * time.Minute

// crlRetry is how long after a fetch failing, the CRL held still valid, it is tried again, the
// checks meanwhile answered with the CRL held. Without a valid CRL, every check fetches, those
// waiting on a fetch in flight taking its result: a side waking from sleep recovers as soon as its
// network does.
const crlRetry = time.Minute

// crlNow returns the current time without its monotonic reading, for tests to move: delays
// between fetches are told apart by dates. The monotonic clock of Go stops on some systems while
// the machine sleeps, and a laptop asleep for days would count only the minutes it was awake.
var crlNow = func() time.Time { return time.Now().Round(0) }

// CRLEvents are told what happens to the CRL of a side, for its holder to log and act on. They are
// called outside any lock of the side, from the goroutine of the fetch.
type CRLEvents struct {
	// Fetched is told a CRL newer than the one held, or the first: a client closes its idle
	// connections, for the next request to check the server against it.
	Fetched func(crl *CRL)
	// Succeeded is told every fetch returning a valid CRL, newer or not: a holder learns that a
	// fetch failing has recovered, without closing connections as Fetched does.
	Succeeded func(crl *CRL)
	// Failed is told a fetch failing or a CRL refused, with the CRL kept, nil when none valid is
	// held: every peer is then refused.
	Failed func(err error, held *CRL)
}

// revocation is the CRL of the CA of a side, fetched from the distribution point of the
// certificate of the side when first needed, again by the first check coming crlRefresh after,
// the checks waiting for that fetch, and at once when the one held is stale.
type revocation struct {
	// address is where the CRL is fetched from: the distribution point of own, never of a peer,
	// which would let a client choose an address for ratd to fetch.
	address string
	// ca is the CA of the side, own its certificate.
	ca, own *x509.Certificate
	// fetch is held while fetching: one fetch at a time, the others waiting for it.
	fetch sync.Mutex
	// mu guards the fields below.
	mu sync.Mutex
	// crl is the last CRL accepted, nil before the first.
	crl *CRL
	// attempted is when the last fetch ended, failed when it failed: the next comes crlRefresh
	// after a success, crlRetry after a failure.
	attempted time.Time
	failed    bool
	// attempts counts the fetches ended, lastErr is the error of the last, nil after a success
	attempts int
	lastErr  error
	// refreshed is what the checks wait on while a fetch due, started by one of them, runs: closed
	// by that fetch recording its outcome, nil when no such fetch runs.
	refreshed chan struct{}
	// events are told what happens to the CRL.
	events []CRLEvents
}

// OnCRL adds events to be told what happens to the CRL of the side (see CRLEvents), to be set
// before the first check. A side whose certificate names no CRL tells nothing.
func (s *Side) OnCRL(events CRLEvents) {
	if s.revocation == nil {
		return
	}
	s.revocation.mu.Lock()
	defer s.revocation.mu.Unlock()
	s.revocation.events = append(s.revocation.events, events)
}

// CRLURL returns the address the CRL of the CA of the side is fetched from, the first distribution
// point of its certificate over https, else over http, or "" when it names none: the CA revokes
// nothing.
func (s *Side) CRLURL() string {
	if s.revocation == nil {
		return ""
	}
	return s.revocation.address
}

// CRL returns the CRL of the CA of the side, valid now: the one held, or fetched from the
// distribution point of the certificate of the side (see CRLURL) when none is held yet, when the
// one held is stale, or when a fetch is due (15 minutes after the last, a minute after a
// failure), so that a side contacts nothing before needing it. It returns nil when the
// certificate names no distribution point. It may thus wait for the PKI, each fetch bounded by
// its timeout, and for more than one: a fetch due failing as the CRL held goes stale, another
// call fetching ahead of it. ctx ending while a fetch due runs, it returns at once, that fetch
// going on for the next calls.
//
// The error wraps ErrCRL when no valid CRL can be had or ctx ended while waiting for a fetch,
// and ErrRevoked when the CRL revokes the certificate of the side itself: a side revoked tells
// it, rather than its peers refusing it. A Side built otherwise than by Load or Parse fetches
// none.
func (s *Side) CRL(ctx context.Context) (*CRL, error) {
	if s.revocation == nil {
		return nil, nil
	}
	return s.revocation.current(ctx)
}

// CheckRevoked returns an error wrapping ErrRevoked when the CRL of the CA of the side (see CRL)
// revokes cert, a certificate of a peer, and the error of CRL when no valid CRL can be had: a side
// whose certificate names a CRL accepts no certificate without it.
//
// A side whose certificate names no CRL refuses a peer whose certificate names one, the error
// wrapping ErrCRL: the CA revokes, which the side can not check, its certificate issued from
// another template than the peer's. The distribution point of the peer is never fetched: a client
// would choose an address for ratd to fetch.
func (s *Side) CheckRevoked(ctx context.Context, cert *x509.Certificate) error {
	if s.revocation == nil && len(cert.CRLDistributionPoints) > 0 {
		own := s.Certificate.Leaf.Subject.CommonName
		return fmt.Errorf("%w: the certificate of %s names a CRL distribution point, the certificate of %s none: "+
			"the CA revokes, which %s can not check", ErrCRL, cert.Subject.CommonName, own, own)
	}
	crl, err := s.CRL(ctx)
	if err != nil || crl == nil {
		return err
	}
	if crl.Revokes(cert) {
		return revokedError(crl, cert)
	}
	return nil
}

// current returns the CRL valid now. With a valid CRL held, it returns it at once, unless a fetch
// is due (see crlRefresh, crlRetry) or in flight: it then waits for that fetch, starting it when
// due, and returns the CRL held once it ended, fetched or kept, or an error wrapping ErrCRL and
// the cause of ctx, ctx ending first. Without a valid CRL held, it fetches it first, each call
// fetching then.
func (r *revocation) current(ctx context.Context) (*CRL, error) {
	now := crlNow()
	r.mu.Lock()
	crl := r.crl
	valid := crl != nil && now.Before(crl.NextUpdate)
	var refreshed chan struct{}
	if valid {
		if r.refreshed == nil && r.due(now) {
			r.refreshed = make(chan struct{})
			// Not under ctx: a check leaving would fail the fetch, the failure recorded leaving
			// the CRL held to answer until crlRetry after. A revoked client canceling its own
			// request would pass with the next.
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), crlTimeout)
				defer cancel()
				_, _ = r.refresh(ctx, false)
			}()
		}
		refreshed = r.refreshed
	}
	r.mu.Unlock()
	// Waiting rather than answering with the CRL held while the fetch runs: the first request
	// after a quiet time would pass, however long after the revocation.
	if refreshed != nil {
		select {
		case <-refreshed:
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: waiting for the CRL fetched from %s: %w", ErrCRL, r.address,
				context.Cause(ctx))
		}
		r.mu.Lock()
		crl = r.crl
		r.mu.Unlock()
		// the fetch failed, and the CRL kept went stale meanwhile
		valid = crlNow().Before(crl.NextUpdate)
	}
	if !valid {
		var err error
		if crl, err = r.refresh(ctx, true); err != nil {
			return nil, err
		}
	}
	if crl.Revokes(r.own) {
		return nil, revokedError(crl, r.own)
	}
	return crl, nil
}

// due tells whether a fetch is due at now, the CRL held being valid. A date before the last fetch,
// the clock set back, makes it due: the delay can not be told. Its caller holds mu.
func (r *revocation) due(now time.Time) bool {
	delay := crlRefresh
	if r.failed {
		delay = crlRetry
	}
	return now.Before(r.attempted) || !now.Before(r.attempted.Add(delay))
}

// refresh fetches the CRL, once the fetch in flight, if any, is done, and returns the CRL held,
// valid now. Waiting, it fetches only when the CRL held is still not valid: another call may have
// fetched it meanwhile. A CRL older than the one held is refused: a CRL replayed would un-revoke
// the certificates revoked since. The events are told once the locks are released: a holder may
// check the side again from them.
func (r *revocation) refresh(ctx context.Context, waiting bool) (*CRL, error) {
	held, fetched, events, newer, err := r.fetchAndRecord(ctx, waiting)
	if fetched == nil && err == nil {
		// another call held a valid CRL already
		return held, nil
	}
	if err != nil {
		for _, e := range events {
			if e.Failed != nil {
				e.Failed(err, held)
			}
		}
		if held == nil {
			return nil, err
		}
		return held, nil
	}
	if newer {
		for _, e := range events {
			if e.Fetched != nil {
				e.Fetched(fetched)
			}
		}
	}
	for _, e := range events {
		if e.Succeeded != nil {
			e.Succeeded(fetched)
		}
	}
	return fetched, nil
}

// fetchAndRecord fetches the CRL and records its outcome, returning what refresh tells: the CRL
// still held valid when the fetch failed, nil when none; the CRL fetched, nil when another call
// held a valid one already; the events to tell, whether the CRL fetched is newer, and the error.
// It tells nothing: the caller tells the events once the locks are released.
func (r *revocation) fetchAndRecord(ctx context.Context, waiting bool) (held, fetched *CRL, events []CRLEvents, newer bool, err error) {
	r.mu.Lock()
	before := r.attempts
	r.mu.Unlock()
	r.fetch.Lock()
	defer r.fetch.Unlock()
	r.mu.Lock()
	held = r.crl
	attempts, lastErr := r.attempts, r.lastErr
	r.mu.Unlock()
	if waiting && held != nil && crlNow().Before(held.NextUpdate) {
		return held, nil, nil, false, nil
	}
	// A fetch ended in failure while this call waited for it: its error, rather than a fetch of
	// its own. During an outage of the PKI, the calls waiting would otherwise fetch one after the
	// other, the last waiting for all of them, up to crlTimeout each. A call coming after it
	// fetches again, as soon as the PKI may be back. Its failure was told already.
	if waiting && attempts != before && lastErr != nil {
		return nil, nil, nil, false, lastErr
	}
	fetched, err = FetchCRL(ctx, r.ca, r.address)
	if err == nil && held != nil && fetched.ThisUpdate.Before(held.ThisUpdate) {
		err = fmt.Errorf("%w: fetched from %s: issued on %s, before the CRL held, issued on %s", ErrCRL, r.address,
			fetched.ThisUpdate.Format(time.RFC3339), held.ThisUpdate.Format(time.RFC3339))
	}
	now := crlNow()
	r.mu.Lock()
	r.attempted, r.failed = now, err != nil
	r.attempts, r.lastErr = r.attempts+1, err
	// The checks waiting for a fetch due are released here, not once the events are told: an
	// event checking the side again would wait for its own fetch. By that fetch alone, never by
	// one of a check lacking a valid CRL, run under the context of that check: the check leaving,
	// its failure would leave the CRL held to answer those waiting. The two only meet around the
	// date the CRL held goes stale, or with the clock set back.
	if !waiting && r.refreshed != nil {
		close(r.refreshed)
		r.refreshed = nil
	}
	newer = err == nil && (held == nil || fetched.ThisUpdate.After(held.ThisUpdate))
	if err == nil {
		r.crl = fetched
	}
	events = slices.Clone(r.events)
	r.mu.Unlock()
	if err != nil {
		// a CRL that went stale meanwhile is no longer held
		if held != nil && !now.Before(held.NextUpdate) {
			held = nil
		}
		return held, nil, events, false, err
	}
	return held, fetched, events, newer, nil
}

// revokedError returns the error telling crl revokes cert.
func revokedError(crl *CRL, cert *x509.Certificate) error {
	return fmt.Errorf("%w: the CRL of the CA, fetched from %s, revokes the certificate of %s (serial %s)",
		ErrRevoked, crl.Address, cert.Subject.CommonName, cert.SerialNumber)
}

// CRL is the revocation list of a CA, checked.
type CRL struct {
	// Address is where it was fetched from.
	Address string
	// ThisUpdate is when the CA issued it, NextUpdate when it goes stale.
	ThisUpdate, NextUpdate time.Time
	// revoked holds the serial numbers revoked, in decimal.
	revoked map[string]bool
}

// Revokes reports whether the CRL revokes cert, a certificate of its CA.
func (c *CRL) Revokes(cert *x509.Certificate) bool {
	return c.revoked[cert.SerialNumber.String()]
}

// Len returns the number of certificates the CRL revokes.
func (c *CRL) Len() int {
	return len(c.revoked)
}

// FetchCRL fetches the CRL of ca from address, over http or https, and checks it at the current
// time: DER or PEM, at most 8 MiB, signed by ca, carrying no critical extension Go does not read
// (a partial, delta or indirect CRL), with a next update that has not passed. Plain http is
// enough: the CRL is signed. The error wraps ErrCRL.
func FetchCRL(ctx context.Context, ca *x509.Certificate, address string) (*CRL, error) {
	data, err := fetch(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("%w: fetching %s: %w", ErrCRL, address, err)
	}
	crl, err := parseCRL(data, ca, crlNow())
	if err != nil {
		return nil, fmt.Errorf("%w: fetched from %s: %w", ErrCRL, address, err)
	}
	crl.Address = address
	return crl, nil
}

// fetch returns the body of a GET of address, refused beyond maxCRLSize.
func fetch(ctx context.Context, address string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := crlClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCRLSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCRLSize {
		return nil, fmt.Errorf("over %d MiB", maxCRLSize>>20)
	}
	return data, nil
}

// parseCRL returns the CRL of ca in data, DER or PEM, checked at now.
func parseCRL(data []byte, ca *x509.Certificate, now time.Time) (*CRL, error) {
	der := data
	if block, _ := pem.Decode(data); block != nil {
		if block.Type != "X509 CRL" {
			return nil, fmt.Errorf("a PEM %s, not a PEM X509 CRL", block.Type)
		}
		der = block.Bytes
	}
	list, err := x509.ParseRevocationList(der)
	if err != nil {
		return nil, err
	}
	return checkCRL(list, ca, now)
}

// checkCRL checks list, the CRL of ca, at now, and returns it.
func checkCRL(list *x509.RevocationList, ca *x509.Certificate, now time.Time) (*CRL, error) {
	// CheckSignatureFrom checks the signature, not the issuer the CRL names: a CA of another name
	// sharing the key of this one is not this CA.
	if !bytes.Equal(list.RawIssuer, ca.RawSubject) {
		return nil, errors.New("not issued by the CA of ca.crt")
	}
	if err := list.CheckSignatureFrom(ca); err != nil {
		return nil, fmt.Errorf("not signed by the CA of ca.crt: %w", err)
	}
	for _, ext := range list.Extensions {
		if ext.Critical && !containsOID(criticalCRLExtensions, ext.Id) {
			return nil, fmt.Errorf("critical extension %s not supported: a partial, delta or indirect CRL", ext.Id)
		}
	}
	revoked := make(map[string]bool, len(list.RevokedCertificateEntries))
	for _, entry := range list.RevokedCertificateEntries {
		for _, ext := range entry.Extensions {
			if ext.Critical && !containsOID(criticalEntryExtensions, ext.Id) {
				return nil, fmt.Errorf("critical extension %s of an entry not supported: an indirect CRL", ext.Id)
			}
		}
		revoked[entry.SerialNumber.String()] = true
	}
	// Without a next update, a CRL never goes stale: one replayed years later would look current.
	if list.NextUpdate.IsZero() {
		return nil, errors.New("no next update")
	}
	if now.After(list.NextUpdate) {
		return nil, fmt.Errorf("stale since %s", list.NextUpdate.Format(time.RFC3339))
	}
	return &CRL{ThisUpdate: list.ThisUpdate, NextUpdate: list.NextUpdate, revoked: revoked}, nil
}

func containsOID(oids []asn1.ObjectIdentifier, oid asn1.ObjectIdentifier) bool {
	for _, o := range oids {
		if o.Equal(oid) {
			return true
		}
	}
	return false
}
