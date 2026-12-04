package salesforce

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// convertSoapPath is the SOAP Partner API endpoint convertLead is called on.
// REST has no lead-conversion endpoint; this is the only documented one.
//
// UNVERIFIED (as of step 2, 2026-12): Salesforce's SOAP API guide places the
// access token in the SessionHeader the same way a session id from the SOAP
// login() call would go there, but this has not yet been proven against a real
// org. If convertLead starts failing with an INVALID_SESSION_ID fault, that is
// the first thing to check — a session obtained through login() may be required
// instead, which would need its own (separately configured) username/password
// flow.
//
// Unlike REST, the SOAP address takes the version without a "v".
const convertSoapPath = "/services/Soap/u/62.0"

// convertedStatus caches, per instance URL, the org's IsConverted Lead status
// (e.g. "Closed - Converted"); orgs can rename it, so it is read once and reused.
var convertedStatusCache sync.Map // instanceURL string -> status string

// convertedLeadStatus returns the org's converted LeadStatus, asking Salesforce
// once per instance URL.
func (a *api) convertedLeadStatus(ctx context.Context) (string, error) {
	_, instanceURL, err := a.cred(ctx, false)
	if err != nil {
		return "", err
	}
	if v, ok := convertedStatusCache.Load(instanceURL); ok {
		return v.(string), nil
	}
	var resp struct {
		Records []struct {
			MasterLabel string `json:"MasterLabel"`
		} `json:"records"`
	}
	soql := "SELECT MasterLabel FROM LeadStatus WHERE IsConverted = true LIMIT 1"
	if err := a.call(ctx, http.MethodGet, soqlPath+"?"+url.Values{"q": {soql}}.Encode(), nil, &resp); err != nil {
		return "", fmt.Errorf("salesforce: look up the converted lead status: %w", err)
	}
	if len(resp.Records) == 0 {
		return "", fmt.Errorf("salesforce: this org has no LeadStatus marked as converted")
	}
	status := resp.Records[0].MasterLabel
	convertedStatusCache.Store(instanceURL, status)
	return status, nil
}

// convertResult is what convertLead did to one lead.
type convertResult struct {
	AccountID string
	ContactID string
}

type soapEnvelope struct {
	XMLName xml.Name `xml:"soapenv:Envelope"`
	NS      string   `xml:"xmlns:soapenv,attr"`
	NSURN   string   `xml:"xmlns:urn,attr"`
	Header  soapHeader
	Body    soapConvertBody
}

type soapHeader struct {
	XMLName xml.Name      `xml:"soapenv:Header"`
	Session sessionHeader `xml:"urn:SessionHeader"`
}

type sessionHeader struct {
	SessionID string `xml:"urn:sessionId"`
}

// soapConvertBody holds the one <urn:convertLead> request, whose <urn:leadConverts>
// child must stay a single nested struct: encoding/xml's Marshal does not merge
// several sibling fields that share a ">"-path prefix into one shared element —
// each would get its own wrapper, which is not what Salesforce expects.
type soapConvertBody struct {
	XMLName     xml.Name    `xml:"soapenv:Body"`
	ConvertLead convertLead `xml:"urn:convertLead"`
}

type convertLead struct {
	LeadConverts leadConvert `xml:"urn:leadConverts"`
}

// leadConvert's fields are in the WSDL's order, which Salesforce's SOAP API expects.
type leadConvert struct {
	ConvertedState  string `xml:"urn:convertedStatus"`
	NoOpportunity   bool   `xml:"urn:doNotCreateOpportunity"`
	LeadID          string `xml:"urn:leadId"`
	OverwriteSource bool   `xml:"urn:overwriteLeadSource"`
	NotifyOwner     bool   `xml:"urn:sendNotificationEmail"`
}

type soapConvertResponse struct {
	Body struct {
		ConvertLeadResponse struct {
			Result struct {
				AccountID string `xml:"accountId"`
				ContactID string `xml:"contactId"`
				Success   bool   `xml:"success"`
				Errors    []struct {
					Message string `xml:"message"`
				} `xml:"errors"`
			} `xml:"result"`
		} `xml:"convertLeadResponse"`
		Fault struct {
			FaultString string `xml:"faultstring"`
		} `xml:"Fault"`
	} `xml:"Body"`
}

// convertLead converts one Salesforce Lead into an Account and Contact, with no
// Opportunity (StoneSuite does not model opportunities). The caller still has to
// write the Account's Type and any fields the standard conversion does not carry
// (see fields.go's accountProps).
func (a *api) convertLead(ctx context.Context, leadID string) (convertResult, error) {
	status, err := a.convertedLeadStatus(ctx)
	if err != nil {
		return convertResult{}, err
	}
	token, instanceURL, err := a.cred(ctx, false)
	if err != nil {
		return convertResult{}, err
	}
	res, status2, err := a.doConvert(ctx, instanceURL, token, leadID, status)
	if err != nil {
		return convertResult{}, err
	}
	if status2 == http.StatusUnauthorized {
		if token, instanceURL, err = a.cred(ctx, true); err != nil {
			return convertResult{}, err
		}
		if res, _, err = a.doConvert(ctx, instanceURL, token, leadID, status); err != nil {
			return convertResult{}, err
		}
	}
	if res.AccountID == "" || res.ContactID == "" {
		return convertResult{}, fmt.Errorf("salesforce: convertLead did not return an account and contact")
	}
	return res, nil
}

func (a *api) doConvert(ctx context.Context, instanceURL, token, leadID, convertedStatus string) (convertResult, int, error) {
	env := soapEnvelope{
		NS:     "http://schemas.xmlsoap.org/soap/envelope/",
		NSURN:  "urn:partner.soap.sforce.com",
		Header: soapHeader{Session: sessionHeader{SessionID: token}},
		Body: soapConvertBody{
			ConvertLead: convertLead{LeadConverts: leadConvert{
				LeadID: leadID, ConvertedState: convertedStatus, NoOpportunity: true,
			}},
		},
	}
	body, err := xml.Marshal(env)
	if err != nil {
		return convertResult{}, 0, fmt.Errorf("salesforce: encode convertLead request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(instanceURL, "/")+convertSoapPath, bytes.NewReader(body))
	if err != nil {
		return convertResult{}, 0, fmt.Errorf("salesforce: build convertLead request: %w", err)
	}
	req.Header.Set("Content-Type", "text/xml; charset=UTF-8")
	req.Header.Set("SOAPAction", `""`)
	resp, err := a.client.http.Do(req)
	if err != nil {
		return convertResult{}, 0, fmt.Errorf("salesforce: convertLead request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return convertResult{}, resp.StatusCode, nil
	}
	var out soapConvertResponse
	if err := xml.NewDecoder(resp.Body).Decode(&out); err != nil {
		return convertResult{}, resp.StatusCode, fmt.Errorf("salesforce: decode convertLead response: %w", err)
	}
	if out.Body.Fault.FaultString != "" {
		return convertResult{}, resp.StatusCode, fmt.Errorf("salesforce: convertLead: %s", out.Body.Fault.FaultString)
	}
	r := out.Body.ConvertLeadResponse.Result
	if !r.Success {
		msgs := make([]string, len(r.Errors))
		for i, e := range r.Errors {
			msgs[i] = e.Message
		}
		return convertResult{}, resp.StatusCode, fmt.Errorf("salesforce: convertLead rejected: %s", strings.Join(msgs, "; "))
	}
	return convertResult{AccountID: r.AccountID, ContactID: r.ContactID}, resp.StatusCode, nil
}
