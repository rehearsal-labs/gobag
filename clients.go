package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// The demo talks to each service as a client would, with the least code that does it: the
// Postgres simple query protocol, the Redis protocol, plain HTTP for S3 and franz-go for Kafka.

// postgres runs SQL as user postgres, which the template trusts, and returns the rows as text.
func postgres(port int, sql string) ([][]string, error) {
	connection, err := net.DialTimeout("tcp", address(port), 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(time.Minute))
	startup := binary.BigEndian.AppendUint32(nil, 3<<16)
	startup = append(startup, "user\x00postgres\x00database\x00postgres\x00\x00"...)
	request := binary.BigEndian.AppendUint32(nil, uint32(len(startup)+4))
	request = append(request, startup...)
	request = append(request, 'Q')
	request = binary.BigEndian.AppendUint32(request, uint32(len(sql)+5))
	request = append(append(request, sql...), 0)
	if _, err := connection.Write(request); err != nil {
		return nil, err
	}

	reader := bufio.NewReader(connection)
	var rows [][]string
	// The first ready message ends the start-up, the second ends the query.
	for ready := 0; ready < 2; {
		header := make([]byte, 5)
		if _, err := io.ReadFull(reader, header); err != nil {
			return nil, err
		}
		body := make([]byte, binary.BigEndian.Uint32(header[1:])-4)
		if _, err := io.ReadFull(reader, body); err != nil {
			return nil, err
		}
		switch header[0] {
		case 'Z':
			ready++
		case 'E':
			for _, field := range strings.Split(string(body), "\x00") {
				if strings.HasPrefix(field, "M") {
					return nil, errors.New(field[1:])
				}
			}
		case 'D':
			row := []string{}
			for count, rest := binary.BigEndian.Uint16(body), body[2:]; count > 0; count-- {
				size := int32(binary.BigEndian.Uint32(rest))
				rest = rest[4:]
				if size < 0 {
					row = append(row, "")
					continue
				}
				row = append(row, string(rest[:size]))
				rest = rest[size:]
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// valkey sends one command and returns its reply: the text of a status reply, or the whole bulk
// string. A missing value reads as an empty string.
func valkey(port int, arguments ...string) (string, error) {
	connection, err := net.DialTimeout("tcp", address(port), 5*time.Second)
	if err != nil {
		return "", err
	}
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(5 * time.Second))
	request := fmt.Sprintf("*%d\r\n", len(arguments))
	for _, argument := range arguments {
		request += fmt.Sprintf("$%d\r\n%s\r\n", len(argument), argument)
	}
	if _, err := connection.Write([]byte(request)); err != nil {
		return "", err
	}
	reader := bufio.NewReader(connection)
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	line = strings.TrimSuffix(line, "\r\n")
	if line == "" {
		return "", errors.New("the reply was empty")
	}
	switch line[0] {
	case '-':
		return "", errors.New(line[1:])
	case '$':
		size, err := strconv.Atoi(line[1:])
		if err != nil || size < 0 {
			return "", err
		}
		value := make([]byte, size)
		_, err = io.ReadFull(reader, value)
		return string(value), err
	}
	return line[1:], nil
}

func demoPostgres(port int) error {
	rows, err := postgres(port, "create table demo (id int primary key, note text); "+
		"insert into demo values (1, 'hello'); select note from demo where id = 1")
	if err == nil && (len(rows) != 1 || rows[0][0] != "hello") {
		err = fmt.Errorf("read %q", rows)
	}
	return err
}

func demoValkey(port int) error {
	if _, err := valkey(port, "SET", "demo", "hello"); err != nil {
		return err
	}
	value, err := valkey(port, "GET", "demo")
	if err == nil && value != "hello" {
		err = fmt.Errorf("read %q", value)
	}
	return err
}

// askS3 signs in as an account that Gobag does not know, whose signature it cannot check.
func askS3(method, url, body string) (*http.Response, error) {
	request, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=gobag-demo/20261223/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=unchecked")
	return http.DefaultClient.Do(request)
}

func demoS3(port int) error {
	bucket := "http://" + address(port) + "/demo"
	for _, write := range []struct{ url, body string }{{bucket, ""}, {bucket + "/hello.txt", "hello"}} {
		response, err := askS3(http.MethodPut, write.url, write.body)
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("write answered %s", response.Status)
		}
	}
	response, err := askS3(http.MethodGet, bucket+"/hello.txt", "")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err == nil && string(body) != "hello" {
		err = fmt.Errorf("read %q", body)
	}
	return err
}

func demoKafka(port int) error {
	client, err := kgo.NewClient(kgo.SeedBrokers(address(port)), kgo.AllowAutoTopicCreation(),
		kgo.DefaultProduceTopic("demo"), kgo.ConsumeTopics("demo"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		return err
	}
	defer client.Close()
	deadline, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.ProduceSync(deadline, kgo.StringRecord("hello")).FirstErr(); err != nil {
		return err
	}
	fetches := client.PollFetches(deadline)
	if err := fetches.Err(); err != nil {
		return err
	}
	if records := fetches.Records(); len(records) != 1 || string(records[0].Value) != "hello" {
		return fmt.Errorf("read %d messages", len(records))
	}
	return nil
}
