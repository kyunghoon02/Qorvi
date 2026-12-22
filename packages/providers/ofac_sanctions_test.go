package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/qorvi/qorvi/packages/domain"
)

const ofacSampleFixture = "testdata/ofac/sdn_advanced_sample.xml"

func openOFACSampleFixture(t *testing.T) *os.File {
	t.Helper()

	file, err := os.Open(ofacSampleFixture)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func TestParseOFACAdvancedSanctionsList(t *testing.T) {
	t.Parallel()

	publication, err := ParseOFACAdvancedSanctionsList(openOFACSampleFixture(t))
	if err != nil {
		t.Fatalf("ParseOFACAdvancedSanctionsList returned error: %v", err)
	}

	if publication.ListSource != domain.SanctionsListOFACSDN {
		t.Fatalf("unexpected list source %q", publication.ListSource)
	}
	if want := time.Date(2026, time.December, 18, 0, 0, 0, 0, time.UTC); !publication.PublishedOn.Equal(want) {
		t.Fatalf("PublishedOn = %s, want %s", publication.PublishedOn, want)
	}
	if publication.PartiesScanned != 3 || publication.PartiesWithAddresses != 2 {
		t.Fatalf("scanned=%d withAddresses=%d, want 3 and 2",
			publication.PartiesScanned, publication.PartiesWithAddresses)
	}

	type summary struct {
		uid, name, entityType, symbol, address, raw string
		family                                      domain.AddressFamily
	}
	got := make([]summary, 0, len(publication.Addresses))
	for _, row := range publication.Addresses {
		got = append(got, summary{
			uid: row.EntityUID, name: row.EntityName, entityType: row.EntityType,
			symbol: row.AssetSymbol, address: row.Address, raw: row.AddressRaw, family: row.AddressFamily,
		})
	}
	want := []summary{
		{"1001", "SAMPLE, Alex", "individual", "ETH", "0x00000000000000000000000000000000000000aa", "0x00000000000000000000000000000000000000Aa", domain.AddressFamilyEVM},
		{"1001", "SAMPLE, Alex", "individual", "ETH", "0x00000000000000000000000000000000000000bb", "0x00000000000000000000000000000000000000bb", domain.AddressFamilyEVM},
		{"1001", "SAMPLE, Alex", "individual", "XBT", "1SampleBitcoinAddressForTestsOnlyXXXX", "1SampleBitcoinAddressForTestsOnlyXXXX", domain.AddressFamilyOther},
		{"1002", "EXAMPLE EXCHANGE LLC", "entity", "USDT", "TSampleTronAddressForTestsOnlyXXXXX", "TSampleTronAddressForTestsOnlyXXXXX", domain.AddressFamilyOther},
		{"1002", "EXAMPLE EXCHANGE LLC", "entity", "USDT", "0x00000000000000000000000000000000000000cc", "0x00000000000000000000000000000000000000CC", domain.AddressFamilyEVM},
		{"1002", "EXAMPLE EXCHANGE LLC", "entity", "ETH", "0x00000000000000000000000000000000000000aa", "0x00000000000000000000000000000000000000AA", domain.AddressFamilyEVM},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected addresses:\n got %#v\nwant %#v", got, want)
	}

	first := publication.Addresses[0]
	if !reflect.DeepEqual(first.Programs, []string{"CYBER2", "DPRK3"}) {
		t.Fatalf("programs = %#v, want sorted [CYBER2 DPRK3]", first.Programs)
	}
	if first.ListedOn == nil || first.ListedOn.Format(time.DateOnly) != "2022-11-08" {
		t.Fatalf("ListedOn = %v, want the earliest entry event 2022-11-08", first.ListedOn)
	}
	if first.RemovedAt != nil {
		t.Fatalf("a published address must not carry RemovedAt")
	}
}

func TestParseOFACAdvancedSanctionsListRejectsUnknownStructure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		document string
		wantErr  error
	}{
		{
			name:     "empty document",
			document: "",
			wantErr:  ErrSanctionsListFormat,
		},
		{
			name:     "different root element",
			document: `<html><body>Service unavailable</body></html>`,
			wantErr:  ErrSanctionsListFormat,
		},
		{
			name: "missing date of issue",
			document: `<Sanctions><ReferenceValueSets><FeatureTypeValues>
				<FeatureType ID="345">Digital Currency Address - ETH</FeatureType>
				</FeatureTypeValues></ReferenceValueSets></Sanctions>`,
			wantErr: ErrSanctionsListFormat,
		},
		{
			name: "no digital currency feature types",
			document: `<Sanctions><DateOfIssue><Year>2026</Year><Month>1</Month><Day>2</Day></DateOfIssue>
				<ReferenceValueSets><FeatureTypeValues><FeatureType ID="25">Website</FeatureType>
				</FeatureTypeValues></ReferenceValueSets></Sanctions>`,
			wantErr: ErrSanctionsListFormat,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseOFACAdvancedSanctionsList(strings.NewReader(test.document))
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
		})
	}
}

func TestParseOFACAdvancedSanctionsListReportsTruncatedDocument(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(ofacSampleFixture)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	_, err = ParseOFACAdvancedSanctionsList(strings.NewReader(string(raw[:len(raw)/2])))
	if err == nil {
		t.Fatal("expected an error for a document cut off mid-download")
	}
}

func TestOFACSanctionsListClientFetchSanctionsList(t *testing.T) {
	t.Parallel()

	var gotUserAgent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUserAgent = r.Header.Get("User-Agent")
		http.ServeFile(w, r, ofacSampleFixture)
	}))
	t.Cleanup(server.Close)

	client := NewOFACSanctionsListClient(server.URL, server.Client())
	publication, err := client.FetchSanctionsList(context.Background())
	if err != nil {
		t.Fatalf("FetchSanctionsList returned error: %v", err)
	}
	if len(publication.Addresses) != 6 {
		t.Fatalf("expected 6 addresses, got %d", len(publication.Addresses))
	}
	if gotUserAgent != ofacUserAgent {
		t.Fatalf("User-Agent = %q, want %q", gotUserAgent, ofacUserAgent)
	}
}

func TestOFACSanctionsListClientRejectsErrorStatus(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "maintenance", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	client := NewOFACSanctionsListClient(server.URL, server.Client())
	if _, err := client.FetchSanctionsList(context.Background()); err == nil {
		t.Fatal("expected an error for a non-200 response")
	}
}

func TestNewOFACSanctionsListClientDefaults(t *testing.T) {
	t.Parallel()

	client := NewOFACSanctionsListClient("  ", nil)
	if client.url != DefaultOFACSDNAdvancedURL {
		t.Fatalf("url = %q, want the default export url", client.url)
	}
	if client.client.Timeout != defaultOFACHTTPTimeout {
		t.Fatalf("timeout = %s, want %s", client.client.Timeout, defaultOFACHTTPTimeout)
	}
}
