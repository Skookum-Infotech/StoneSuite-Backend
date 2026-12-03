package salesforce

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConvertEnvelopeShape proves the SOAP request has exactly one
// <urn:convertLead><urn:leadConverts> pair, not one wrapper per field — the
// bug encoding/xml's Marshal would produce from three sibling ">"-path tags.
func TestConvertEnvelopeShape(t *testing.T) {
	env := soapEnvelope{
		NS:     "http://schemas.xmlsoap.org/soap/envelope/",
		NSURN:  "urn:partner.soap.sforce.com",
		Header: soapHeader{Session: sessionHeader{SessionID: "tok"}},
		Body: soapConvertBody{
			ConvertLead: convertLead{LeadConverts: leadConvert{
				LeadID: "00Qxx", ConvertedState: "Closed - Converted", NoOpportunity: true,
			}},
		},
	}
	out, err := xml.Marshal(env)
	require.NoError(t, err)
	body := string(out)

	assert.Equal(t, 1, strings.Count(body, "<urn:convertLead>"), "exactly one convertLead element")
	assert.Equal(t, 1, strings.Count(body, "<urn:leadConverts>"), "exactly one leadConverts element")
	assert.Contains(t, body, "<urn:sessionId>tok</urn:sessionId>")
	assert.Contains(t, body, "<urn:leadId>00Qxx</urn:leadId>")
	assert.Contains(t, body, "<urn:convertedStatus>Closed - Converted</urn:convertedStatus>")
	assert.Contains(t, body, "<urn:doNotCreateOpportunity>true</urn:doNotCreateOpportunity>")
}

func TestDoConvertSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/services/Soap/u/"+apiVersion, r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		assert.Contains(t, string(body), "<urn:sessionId>the-token</urn:sessionId>")
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/">
  <soapenv:Body>
    <convertLeadResponse>
      <result>
        <accountId>001xx</accountId>
        <contactId>003xx</contactId>
        <success>true</success>
      </result>
    </convertLeadResponse>
  </soapenv:Body>
</soapenv:Envelope>`))
	}))
	defer srv.Close()

	a := &api{client: NewClient(Config{})}
	res, status, err := a.doConvert(context.Background(), srv.URL, "the-token", "00Qxx", "Closed - Converted")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "001xx", res.AccountID)
	assert.Equal(t, "003xx", res.ContactID)
}

func TestDoConvertRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/">
  <soapenv:Body>
    <convertLeadResponse>
      <result>
        <success>false</success>
        <errors><message>Required fields are missing: [LastName]</message></errors>
      </result>
    </convertLeadResponse>
  </soapenv:Body>
</soapenv:Envelope>`))
	}))
	defer srv.Close()

	a := &api{client: NewClient(Config{})}
	_, _, err := a.doConvert(context.Background(), srv.URL, "tok", "00Qxx", "Closed - Converted")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "LastName")
}

func TestDoConvertFault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/">
  <soapenv:Body>
    <soapenv:Fault>
      <faultcode>sf:INVALID_SESSION_ID</faultcode>
      <faultstring>INVALID_SESSION_ID: Invalid Session ID found</faultstring>
    </soapenv:Fault>
  </soapenv:Body>
</soapenv:Envelope>`))
	}))
	defer srv.Close()

	a := &api{client: NewClient(Config{})}
	_, _, err := a.doConvert(context.Background(), srv.URL, "tok", "00Qxx", "Closed - Converted")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "INVALID_SESSION_ID")
}

func TestDoConvertUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	a := &api{client: NewClient(Config{})}
	_, status, err := a.doConvert(context.Background(), srv.URL, "tok", "00Qxx", "Closed - Converted")
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, status)
}
