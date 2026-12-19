package backupstorage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

func objectURL(cfg Config, name string) (*url.URL, error) {
	var target *url.URL
	switch cfg.Kind {
	case "oss", "cos":
		host, err := cloudHost(cfg)
		if err != nil {
			return nil, err
		}
		target = &url.URL{Scheme: "https", Host: host}
	default:
		u, err := endpoint(cfg.Endpoint, cfg.Kind == "webdav")
		if err != nil {
			return nil, err
		}
		target = u
		if cfg.Kind == "s3" {
			target.Path = "/" + cfg.Bucket
		}
	}
	target.RawPath = ""
	target.Path = strings.TrimSuffix(target.Path, "/") + "/"
	if cfg.Prefix != "" {
		target.Path += strings.TrimSuffix(cfg.Prefix, "/") + "/"
	}
	target.Path += name
	return target, nil
}

func request(ctx context.Context, cfg Config, name string, source *os.File, size int64) (*http.Request, error) {
	u, err := objectURL(cfg, name)
	if err != nil {
		return nil, err
	}
	method := http.MethodGet
	var body io.Reader
	if source != nil {
		method = http.MethodPut
		body = io.NewSectionReader(source, 0, size)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, ErrInvalid
	}
	if source != nil {
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("If-None-Match", "*")
	}
	if cfg.Kind == "webdav" {
		req.SetBasicAuth(cfg.Username, cfg.Secret)
		return req, nil
	}
	// Sign the complete payload, including for HTTP MinIO on a private LAN.
	// A separate section reader leaves both the upload and source offsets intact.
	hash := sha256.New()
	if source != nil {
		if err := copyObject(ctx, hash, io.NewSectionReader(source, 0, size), size, maxSinglePut); err != nil {
			return nil, err
		}
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	req.Header.Set("X-Amz-Content-Sha256", digest)
	credentials := aws.Credentials{AccessKeyID: cfg.Username, SecretAccessKey: cfg.Secret}
	signer := v4.NewSigner(func(opt *v4.SignerOptions) { opt.DisableURIPathEscaping = true })
	if err := signer.SignHTTP(ctx, credentials, req, digest, "s3", cfg.Region, time.Now()); err != nil {
		return nil, ErrInvalid
	}
	return req, nil
}

type uploadBody struct {
	io.ReadCloser
	sent atomic.Int64
}

func (b *uploadBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	b.sent.Add(int64(n))
	return n, err
}

func transfer(ctx context.Context, cfg Config, name string, source *os.File, size int64, dst io.Writer) error {
	req, err := request(ctx, cfg, name, source, size)
	if err != nil {
		return err
	}
	var upload *uploadBody
	if source != nil {
		upload = &uploadBody{ReadCloser: req.Body}
		req.Body = upload
	}
	// Per-transfer transport without proxy inheritance, redirects or shared
	// connections. Credentials must only reach the configured origin.
	transport := &http.Transport{
		DialContext:            storageDial(req.URL.Scheme == "https"),
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  60 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
		DisableKeepAlives:      true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if os.IsTimeout(err) {
			return context.DeadlineExceeded
		}
		return ErrUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrPermission
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict, http.StatusPreconditionFailed, http.StatusLocked:
		return ErrConflict
	case http.StatusRequestEntityTooLarge:
		return ErrTooLarge
	case http.StatusInsufficientStorage:
		return ErrNoSpace
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		if source != nil {
			// A proxy can return a 2xx response before the transport has
			// even read the full request body. Read-back remains mandatory.
			if upload.sent.Load() != size {
				return ErrIncomplete
			}
			return ctx.Err()
		}
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" ||
			(resp.Header.Get("Content-Encoding") != "" && !strings.EqualFold(resp.Header.Get("Content-Encoding"), "identity")) {
			return ErrIncomplete
		}
		return copyObject(ctx, dst, resp.Body, resp.ContentLength, maxBytes(cfg.Kind))
	case http.StatusPartialContent:
		return ErrIncomplete
	default:
		return ErrUnavailable
	}
}

// A slow transfer may run for hours. Stop an idle connection much sooner.
// A pending read for the response must stay alive while PUT is still writing.
type storageConn struct {
	net.Conn
	idle time.Duration
}

func (c *storageConn) Read(buf []byte) (int, error) {
	if err := c.SetDeadline(time.Now().Add(c.idle)); err != nil {
		return 0, err
	}
	return c.Conn.Read(buf)
}

func (c *storageConn) Write(buf []byte) (int, error) {
	if err := c.SetDeadline(time.Now().Add(c.idle)); err != nil {
		return 0, err
	}
	return c.Conn.Write(buf)
}

// Resolve once per connection and dial only checked IPs. LAN storage is an
// explicit use case. Never send Basic credentials in cleartext over the WAN.
func storageDial(https bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, ErrInvalid
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, ErrUnavailable
		}
		for _, ip := range ips {
			if !allowedIP(ip, https) {
				continue
			}
			conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return &storageConn{Conn: conn, idle: 90 * time.Second}, nil
			}
		}
		return nil, ErrUnavailable
	}
}
