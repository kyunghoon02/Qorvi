package providers

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/qorvi/qorvi/packages/domain"
)

const (
	// DefaultOFACSDNAdvancedURL is the Sanctions List Service export of the SDN
	// list in the "advanced" XML format, the only OFAC format that carries
	// digital currency addresses as typed fields.
	DefaultOFACSDNAdvancedURL = "https://sanctionslistservice.ofac.treas.gov/api/PublicationPreview/exports/SDN_ADVANCED.XML"

	defaultOFACHTTPTimeout  = 5 * time.Minute
	ofacMaxResponseBytes    = 1 << 30
	ofacDigitalCurrencyMark = "Digital Currency Address - "
	ofacUserAgent           = "qorvi-sanctions-sync/1.0"
)

// ErrSanctionsListFormat means the publication could be read but did not have
// the structure the parser relies on. Callers must not treat it as an empty
// list: an empty result would remove every stored address.
var ErrSanctionsListFormat = errors.New("sanctions list format not recognised")

// SanctionsListPublication is one published version of a sanctions list,
// reduced to its digital currency addresses.
type SanctionsListPublication struct {
	ListSource  string
	PublishedOn time.Time
	Addresses   []domain.SanctionedAddress
	// PartiesScanned and PartiesWithAddresses describe how much of the list was
	// read, so a sync run can be checked against the size of the source.
	PartiesScanned       int
	PartiesWithAddresses int
}

type OFACSanctionsListClient struct {
	url    string
	client *http.Client
}

func NewOFACSanctionsListClient(rawURL string, client *http.Client) *OFACSanctionsListClient {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		trimmed = DefaultOFACSDNAdvancedURL
	}
	if client == nil {
		client = &http.Client{Timeout: defaultOFACHTTPTimeout}
	}
	return &OFACSanctionsListClient{url: trimmed, client: client}
}

// FetchSanctionsList downloads the list and parses it while it streams. The
// file is larger than 100 MB, so the body is never held in memory as a whole.
func (c *OFACSanctionsListClient) FetchSanctionsList(ctx context.Context) (SanctionsListPublication, error) {
	if c == nil {
		return SanctionsListPublication{}, fmt.Errorf("ofac sanctions list client is nil")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, http.NoBody)
	if err != nil {
		return SanctionsListPublication{}, fmt.Errorf("build ofac sanctions list request: %w", err)
	}
	req.Header.Set("Accept", "application/xml, text/xml")
	req.Header.Set("User-Agent", ofacUserAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return SanctionsListPublication{}, fmt.Errorf("fetch ofac sanctions list: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return SanctionsListPublication{}, fmt.Errorf("fetch ofac sanctions list: unexpected status %d", resp.StatusCode)
	}

	publication, err := ParseOFACAdvancedSanctionsList(io.LimitReader(resp.Body, ofacMaxResponseBytes))
	if err != nil {
		return SanctionsListPublication{}, fmt.Errorf("parse ofac sanctions list: %w", err)
	}
	return publication, nil
}

type ofacDate struct {
	Year  string `xml:"Year"`
	Month string `xml:"Month"`
	Day   string `xml:"Day"`
}

func (d ofacDate) time() (time.Time, bool) {
	year, yearErr := strconv.Atoi(strings.TrimSpace(d.Year))
	month, monthErr := strconv.Atoi(strings.TrimSpace(d.Month))
	day, dayErr := strconv.Atoi(strings.TrimSpace(d.Day))
	if yearErr != nil || monthErr != nil || dayErr != nil {
		return time.Time{}, false
	}
	if year < 1900 || month < 1 || month > 12 || day < 1 || day > 31 {
		return time.Time{}, false
	}
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC), true
}

type ofacReferenceValue struct {
	ID          string `xml:"ID,attr"`
	PartyTypeID string `xml:"PartyTypeID,attr"`
	Value       string `xml:",chardata"`
}

type ofacDistinctParty struct {
	FixedRef string        `xml:"FixedRef,attr"`
	Profiles []ofacProfile `xml:"Profile"`
}

type ofacProfile struct {
	ID             string         `xml:"ID,attr"`
	PartySubTypeID string         `xml:"PartySubTypeID,attr"`
	Identities     []ofacIdentity `xml:"Identity"`
	Features       []ofacFeature  `xml:"Feature"`
}

type ofacIdentity struct {
	Primary        string              `xml:"Primary,attr"`
	Aliases        []ofacAlias         `xml:"Alias"`
	NamePartGroups []ofacNamePartGroup `xml:"NamePartGroups>MasterNamePartGroup>NamePartGroup"`
}

type ofacAlias struct {
	Primary string               `xml:"Primary,attr"`
	Names   []ofacDocumentedName `xml:"DocumentedName"`
}

type ofacDocumentedName struct {
	Parts []ofacNamePart `xml:"DocumentedNamePart>NamePartValue"`
}

type ofacNamePart struct {
	GroupID string `xml:"NamePartGroupID,attr"`
	Value   string `xml:",chardata"`
}

type ofacNamePartGroup struct {
	ID             string `xml:"ID,attr"`
	NamePartTypeID string `xml:"NamePartTypeID,attr"`
}

type ofacFeature struct {
	FeatureTypeID string `xml:"FeatureTypeID,attr"`
	Versions      []struct {
		Details []string `xml:"VersionDetail"`
	} `xml:"FeatureVersion"`
}

type ofacSanctionsEntry struct {
	ProfileID string `xml:"ProfileID,attr"`
	Events    []struct {
		Date ofacDate `xml:"Date"`
	} `xml:"EntryEvent"`
	Measures []struct {
		SanctionsTypeID string `xml:"SanctionsTypeID,attr"`
		Comment         string `xml:"Comment"`
	} `xml:"SanctionsMeasure"`
}

type ofacParsedParty struct {
	uid        string
	name       string
	entityType string
	addresses  []ofacParsedAddress
}

type ofacParsedAddress struct {
	symbol string
	raw    string
}

// ParseOFACAdvancedSanctionsList reads an SDN_ADVANCED.XML document and returns
// its digital currency addresses.
//
// The document is read in one forward pass. It lists reference values first,
// then every listed party, then the sanctions entry of each party, so the
// parser keeps only what later sections need: the reference values, and the
// parties that carry at least one digital currency address (about 1 in 100).
func ParseOFACAdvancedSanctionsList(reader io.Reader) (SanctionsListPublication, error) {
	decoder := xml.NewDecoder(reader)

	publication := SanctionsListPublication{ListSource: domain.SanctionsListOFACSDN}

	assetSymbols := map[string]string{}       // feature type id -> asset symbol
	partyTypeBySubType := map[string]string{} // party sub type id -> party type id
	partyTypes := map[string]string{}         // party type id -> name
	sanctionsTypes := map[string]string{}     // sanctions type id -> name
	lastNameTypes := map[string]struct{}{}    // name part type ids that mean "Last Name"

	parties := map[string]*ofacParsedParty{} // profile id -> party with addresses
	partyOrder := []string{}
	programs := map[string][]string{}
	listedOn := map[string]time.Time{}

	sawRoot := false
	inReferenceValues := false

	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return SanctionsListPublication{}, fmt.Errorf("read xml: %w", err)
		}

		switch element := token.(type) {
		case xml.EndElement:
			if element.Name.Local == "ReferenceValueSets" {
				inReferenceValues = false
			}
		case xml.StartElement:
			name := element.Name.Local
			if !sawRoot {
				if name != "Sanctions" {
					return SanctionsListPublication{}, fmt.Errorf("%w: root element is %q", ErrSanctionsListFormat, name)
				}
				sawRoot = true
				continue
			}

			switch {
			case name == "ReferenceValueSets":
				inReferenceValues = true

			case name == "DateOfIssue":
				var issued ofacDate
				if err := decoder.DecodeElement(&issued, &element); err != nil {
					return SanctionsListPublication{}, fmt.Errorf("decode date of issue: %w", err)
				}
				if publishedOn, ok := issued.time(); ok {
					publication.PublishedOn = publishedOn
				}

			case inReferenceValues && isOFACReferenceValue(name):
				var value ofacReferenceValue
				if err := decoder.DecodeElement(&value, &element); err != nil {
					return SanctionsListPublication{}, fmt.Errorf("decode reference value %s: %w", name, err)
				}
				text := strings.TrimSpace(value.Value)
				switch name {
				case "FeatureType":
					if symbol, ok := strings.CutPrefix(text, ofacDigitalCurrencyMark); ok {
						assetSymbols[value.ID] = strings.ToUpper(strings.TrimSpace(symbol))
					}
				case "PartySubType":
					partyTypeBySubType[value.ID] = value.PartyTypeID
				case "PartyType":
					partyTypes[value.ID] = strings.ToLower(text)
				case "SanctionsType":
					sanctionsTypes[value.ID] = text
				case "NamePartType":
					if text == "Last Name" {
						lastNameTypes[value.ID] = struct{}{}
					}
				}

			case name == "DistinctParty":
				var party ofacDistinctParty
				if err := decoder.DecodeElement(&party, &element); err != nil {
					return SanctionsListPublication{}, fmt.Errorf("decode distinct party: %w", err)
				}
				publication.PartiesScanned++
				for _, profile := range party.Profiles {
					parsed, ok := parseOFACProfile(profile, assetSymbols, partyTypeBySubType, partyTypes, lastNameTypes)
					if !ok {
						continue
					}
					if _, duplicate := parties[parsed.uid]; duplicate {
						continue
					}
					parties[parsed.uid] = &parsed
					partyOrder = append(partyOrder, parsed.uid)
				}

			case name == "SanctionsEntry":
				var entry ofacSanctionsEntry
				if err := decoder.DecodeElement(&entry, &element); err != nil {
					return SanctionsListPublication{}, fmt.Errorf("decode sanctions entry: %w", err)
				}
				if _, tracked := parties[entry.ProfileID]; !tracked {
					continue
				}
				for _, measure := range entry.Measures {
					program := strings.TrimSpace(measure.Comment)
					if sanctionsTypes[measure.SanctionsTypeID] == "Program" && program != "" {
						programs[entry.ProfileID] = append(programs[entry.ProfileID], program)
					}
				}
				for _, event := range entry.Events {
					eventDate, ok := event.Date.time()
					if !ok {
						continue
					}
					if current, known := listedOn[entry.ProfileID]; !known || eventDate.Before(current) {
						listedOn[entry.ProfileID] = eventDate
					}
				}
			}
		}
	}

	if !sawRoot {
		return SanctionsListPublication{}, fmt.Errorf("%w: document is empty", ErrSanctionsListFormat)
	}
	if publication.PublishedOn.IsZero() {
		return SanctionsListPublication{}, fmt.Errorf("%w: date of issue is missing", ErrSanctionsListFormat)
	}
	if len(assetSymbols) == 0 {
		return SanctionsListPublication{}, fmt.Errorf("%w: no digital currency address feature types", ErrSanctionsListFormat)
	}

	publication.PartiesWithAddresses = len(partyOrder)
	seen := map[domain.SanctionedAddressKey]struct{}{}
	for _, uid := range partyOrder {
		party := parties[uid]
		partyPrograms := uniqueSortedStrings(programs[uid])
		var partyListedOn *time.Time
		if value, ok := listedOn[uid]; ok {
			copied := value
			partyListedOn = &copied
		}
		for _, address := range party.addresses {
			key, family := domain.NormalizeScreeningAddress(address.raw)
			row := domain.SanctionedAddress{
				ListSource:    domain.SanctionsListOFACSDN,
				EntityUID:     party.uid,
				EntityName:    party.name,
				EntityType:    party.entityType,
				Programs:      partyPrograms,
				ListedOn:      partyListedOn,
				AssetSymbol:   address.symbol,
				Address:       key,
				AddressRaw:    strings.TrimSpace(address.raw),
				AddressFamily: family,
			}
			if _, duplicate := seen[row.Key()]; duplicate {
				continue
			}
			seen[row.Key()] = struct{}{}
			publication.Addresses = append(publication.Addresses, row)
		}
	}

	return publication, nil
}

func isOFACReferenceValue(name string) bool {
	switch name {
	case "FeatureType", "PartySubType", "PartyType", "SanctionsType", "NamePartType":
		return true
	}
	return false
}

func parseOFACProfile(
	profile ofacProfile,
	assetSymbols map[string]string,
	partyTypeBySubType map[string]string,
	partyTypes map[string]string,
	lastNameTypes map[string]struct{},
) (ofacParsedParty, bool) {
	uid := strings.TrimSpace(profile.ID)
	if uid == "" {
		return ofacParsedParty{}, false
	}

	addresses := make([]ofacParsedAddress, 0)
	for _, feature := range profile.Features {
		symbol, isDigitalCurrency := assetSymbols[feature.FeatureTypeID]
		if !isDigitalCurrency {
			continue
		}
		for _, version := range feature.Versions {
			for _, detail := range version.Details {
				raw := strings.TrimSpace(detail)
				if raw != "" {
					addresses = append(addresses, ofacParsedAddress{symbol: symbol, raw: raw})
				}
			}
		}
	}
	if len(addresses) == 0 {
		return ofacParsedParty{}, false
	}

	return ofacParsedParty{
		uid:        uid,
		name:       ofacPrimaryName(profile.Identities, lastNameTypes),
		entityType: partyTypes[partyTypeBySubType[profile.PartySubTypeID]],
		addresses:  addresses,
	}, true
}

// ofacPrimaryName returns the primary Latin-script name of a party. People are
// written "LAST, First" the way OFAC prints them; everything else is the name
// parts in document order.
func ofacPrimaryName(identities []ofacIdentity, lastNameTypes map[string]struct{}) string {
	for _, identity := range identities {
		if identity.Primary != "true" {
			continue
		}
		groupTypes := make(map[string]string, len(identity.NamePartGroups))
		for _, group := range identity.NamePartGroups {
			groupTypes[group.ID] = group.NamePartTypeID
		}
		for _, alias := range identity.Aliases {
			if alias.Primary != "true" || len(alias.Names) == 0 {
				continue
			}
			lastNames := make([]string, 0, 1)
			otherNames := make([]string, 0, 2)
			for _, part := range alias.Names[0].Parts {
				value := strings.TrimSpace(part.Value)
				if value == "" {
					continue
				}
				if _, isLastName := lastNameTypes[groupTypes[part.GroupID]]; isLastName {
					lastNames = append(lastNames, value)
				} else {
					otherNames = append(otherNames, value)
				}
			}
			switch {
			case len(lastNames) > 0 && len(otherNames) > 0:
				return strings.Join(lastNames, " ") + ", " + strings.Join(otherNames, " ")
			case len(lastNames) > 0:
				return strings.Join(lastNames, " ")
			default:
				return strings.Join(otherNames, " ")
			}
		}
	}
	return ""
}
