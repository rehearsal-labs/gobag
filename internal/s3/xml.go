package s3

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	xmlHeader = `<?xml version="1.0" encoding="UTF-8"?>` + "\n"
	namespace = "http://s3.amazonaws.com/doc/2006-03-01/"

	// maxDocument is above the largest document S3 takes, a list of 1,000 keys to delete or of
	// 10,000 parts.
	maxDocument = 4 << 20
)

// text is a string that may hold any character of a key. Go would replace the control characters.
type text string

func (t text) MarshalXML(encoder *xml.Encoder, start xml.StartElement) error {
	return encoder.EncodeElement(struct {
		Escaped string `xml:",innerxml"`
	}{escape(string(t))}, start)
}

func escape(value string) string {
	var escaped strings.Builder
	for _, one := range value {
		switch {
		case one == '&':
			escaped.WriteString("&amp;")
		case one == '<':
			escaped.WriteString("&lt;")
		case one == '>':
			escaped.WriteString("&gt;")
		case one == '"':
			escaped.WriteString("&quot;")
		case one < ' ':
			fmt.Fprintf(&escaped, "&#x%x;", one)
		default:
			escaped.WriteRune(one)
		}
	}
	return escaped.String()
}

// unknown collects the elements that a document should not have.
type unknown []struct{}

// timestamp is how S3 writes a time in XML.
func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// write answers with status 200 and a document, whose type names the element and the namespace.
func (c *call) write(document any) error { return c.writeWith(http.StatusOK, document) }

func (c *call) writeWith(status int, document any) error {
	encoded, err := xml.Marshal(document)
	if err != nil {
		return err
	}
	c.set("Content-Type", "application/xml")
	c.set("Content-Length", strconv.Itoa(len(xmlHeader)+len(encoded)))
	c.begin(status)
	io.WriteString(c.answer, xmlHeader)
	c.answer.Write(encoded)
	return nil
}

// document reads the body into a value. An empty body leaves it as it was and reports false.
func (c *call) document(into any) (bool, error) {
	var body bytes.Buffer
	if _, err := c.receive(limited{&body, maxDocument}, ""); err != nil {
		return false, err
	}
	if body.Len() == 0 {
		return false, nil
	}
	if err := xml.Unmarshal(body.Bytes(), into); err != nil {
		return false, malformedXML()
	}
	return true, nil
}

// configuration is document for a request that sets something, and so needs a body.
func (c *call) configuration(into any) error {
	found, err := c.document(into)
	if err == nil && !found {
		return badRequest("MissingRequestBodyError", "Request Body is empty")
	}
	return err
}

// limited is a buffer that refuses more than its limit.
type limited struct {
	*bytes.Buffer
	limit int
}

func (l limited) Write(b []byte) (int, error) {
	if l.Len()+len(b) > l.limit {
		return 0, malformedXML()
	}
	return l.Buffer.Write(b)
}
