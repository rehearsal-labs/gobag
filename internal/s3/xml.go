package s3

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	xmlHeader = `<?xml version="1.0" encoding="UTF-8"?>` + "\n"
	namespace = "http://s3.amazonaws.com/doc/2006-03-01/"

	timestampFormat = "2006-01-02T15:04:05.000Z"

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
func timestamp(t time.Time) string { return t.UTC().Format(timestampFormat) }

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
	body, err := c.readDocument(into)
	return body != nil, err
}

func (c *call) readDocument(into any) ([]byte, error) {
	var body bytes.Buffer
	if _, err := c.receive(limited{&body, maxDocument}, ""); err != nil {
		return nil, err
	}
	if body.Len() == 0 {
		return nil, nil
	}
	if err := xml.Unmarshal(body.Bytes(), into); err != nil {
		return nil, malformedXML()
	}
	return body.Bytes(), nil
}

// exactDocument is document for a value that has a place for each element S3 knows: a pointer or a
// list for one that may be absent. Go alone would ignore an element that is unknown, repeated or
// missing, which S3 refuses.
func (c *call) exactDocument(into any) (bool, error) {
	body, err := c.readDocument(into)
	if body == nil || err != nil {
		return false, err
	}
	kept, err := xml.Marshal(into)
	if err == nil && !slices.Equal(elements(body), elements(kept)) {
		err = malformedXML()
	}
	return true, err
}

// elements lists the elements of a document in any order, each with those around it.
func elements(document []byte) []string {
	var around, found []string
	decoder := xml.NewDecoder(bytes.NewReader(document))
	for {
		token, err := decoder.Token()
		if err != nil {
			slices.Sort(found)
			return found
		}
		switch token := token.(type) {
		case xml.StartElement:
			around = append(around, token.Name.Local)
			found = append(found, strings.Join(around, "/"))
		case xml.EndElement:
			around = around[:len(around)-1]
		}
	}
}

// configuration is document for a request that sets something, and so needs a body.
func (c *call) configuration(into any) error { return needed(c.document(into)) }

func needed(found bool, err error) error {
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
