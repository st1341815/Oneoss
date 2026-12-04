package s3

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"strconv"
	"strings"
)

// errChecksumMismatch 让 handler 能把 trailer 校验失败映射成 BadDigest，
// 而不是笼统的 InvalidArgument。
var errChecksumMismatch = errors.New("checksum mismatch")

// chunkedReader decodes the aws-chunked transfer encoding used by AWS SDKs.
// Chunk signatures are verified when the request was signed with the streaming
// payload scheme; unsigned trailer requests are decoded and their trailer is
// consumed but cannot be authenticated at the chunk level.
//
// 签名链：第一个 chunk 的 previous-signature 是 seed signature，即
// Authorization 头里的 Signature。链一旦断在起点，后续每个 chunk 都会
// 连锁不匹配——所以 prevSig 必须由 authInfo.SeedSignature 初始化。
type chunkedReader struct {
	br         *bufio.Reader
	signingKey []byte
	scope      string
	amzDate    string
	prevSig    string
	verify     bool

	// 请求头 x-amz-trailer 声明的 trailer 名（小写）。按名字预先建 hash，
	// 边解码边累计，读到终止块后用 trailer 里的值比对。
	trailerNames []string
	hashes       map[string]hash.Hash

	remaining int64 // decoded bytes left (0 = unknown)
	chunk     []byte
	off       int
	done      bool
	err       error
}

func newChunkedReader(r io.Reader, a *authInfo, decodedLen int64, verify bool, trailerNames []string) *chunkedReader {
	c := &chunkedReader{
		br:           bufio.NewReaderSize(r, 64*1024),
		verify:       verify && a != nil,
		remaining:    decodedLen,
		trailerNames: trailerNames,
		hashes:       newChecksumHashes(trailerNames),
	}
	if a != nil {
		c.signingKey = a.SigningKey
		c.scope = a.Scope
		c.amzDate = a.AmzDate
		c.prevSig = a.SeedSignature
	}
	return c
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	for c.off >= len(c.chunk) {
		if c.done {
			return 0, io.EOF
		}
		if err := c.nextChunk(); err != nil {
			c.err = err
			return 0, err
		}
	}
	n := copy(p, c.chunk[c.off:])
	c.off += n
	return n, nil
}

func (c *chunkedReader) nextChunk() error {
	line, err := c.readLine()
	if err != nil {
		return err
	}
	if line == "" {
		return io.ErrUnexpectedEOF
	}
	sizePart, rest, _ := strings.Cut(line, ";")
	size, err := strconv.ParseInt(strings.TrimSpace(sizePart), 16, 64)
	if err != nil || size < 0 || size > 64<<20 {
		return fmt.Errorf("invalid aws-chunked size")
	}
	sig := ""
	if strings.HasPrefix(rest, "chunk-signature=") {
		sig = strings.TrimSpace(strings.TrimPrefix(rest, "chunk-signature="))
	}

	if size == 0 {
		// 终止块（0 字节）同样带签名，其 string-to-sign 用最后一个数据块的
		// 签名作 previous-signature、空数据哈希。不校验就等于允许尾部截断。
		if c.verify {
			if sig == "" {
				return fmt.Errorf("missing final chunk signature")
			}
			stringToSign := strings.Join([]string{
				"AWS4-HMAC-SHA256-PAYLOAD",
				c.amzDate,
				c.scope,
				c.prevSig,
				emptySHA256,
				emptySHA256,
			}, "\n")
			want := hex.EncodeToString(hmacSHA256(c.signingKey, stringToSign))
			if !hmac.Equal([]byte(want), []byte(strings.ToLower(sig))) {
				return fmt.Errorf("final chunk signature mismatch")
			}
			c.prevSig = strings.ToLower(sig)
		}
		return c.finish()
	}

	data := make([]byte, size)
	if _, err := io.ReadFull(c.br, data); err != nil {
		return io.ErrUnexpectedEOF
	}
	trailer, err := c.readLine()
	if err != nil {
		return err
	}
	if trailer != "" {
		return fmt.Errorf("invalid chunk terminator")
	}
	if c.verify {
		if sig == "" {
			return fmt.Errorf("missing chunk signature")
		}
		stringToSign := strings.Join([]string{
			"AWS4-HMAC-SHA256-PAYLOAD",
			c.amzDate,
			c.scope,
			c.prevSig,
			emptySHA256,
			sha256Hex(data),
		}, "\n")
		want := hex.EncodeToString(hmacSHA256(c.signingKey, stringToSign))
		if !hmac.Equal([]byte(want), []byte(strings.ToLower(sig))) {
			return fmt.Errorf("chunk signature mismatch")
		}
		c.prevSig = strings.ToLower(sig)
	}
	if c.remaining > 0 {
		if int64(len(data)) > c.remaining {
			return fmt.Errorf("aws-chunked body exceeds declared length")
		}
		c.remaining -= int64(len(data))
	}
	for _, h := range c.hashes {
		_, _ = h.Write(data)
	}
	c.chunk = data
	c.off = 0
	return nil
}

// finish 读取终止块之后的 trailer 头，并校验其中声明的 checksum。
// 尾部校验是 aws-chunked 唯一的完整性兜底：chunk 签名只覆盖 chunk 自身，
// 不覆盖客户端声明的对象级 checksum。
func (c *chunkedReader) finish() error {
	trailers := map[string]string{}
	for {
		l, err := c.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if l == "" {
			break
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		trailers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	for name, h := range c.hashes {
		got, ok := trailers[name]
		if !ok || got == "" {
			continue
		}
		want, err := base64.StdEncoding.DecodeString(got)
		if err != nil {
			return fmt.Errorf("%w: %s is not valid base64", errChecksumMismatch, name)
		}
		if !hmac.Equal(want, h.Sum(nil)) {
			return fmt.Errorf("%w: %s", errChecksumMismatch, name)
		}
	}
	c.done = true
	return nil
}

func (c *chunkedReader) readLine() (string, error) {
	line, err := c.br.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// newChecksumHashes 按 x-amz-trailer 声明的算法建 hash。不认识的算法返回
// nil 并跳过校验：宁可少一层校验，也不能因为算法名不认识而拒收合法请求。
// CRC64NVME 未实现（Go 标准库无对应多项式），同样跳过。
func newChecksumHashes(names []string) map[string]hash.Hash {
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]hash.Hash, len(names))
	for _, name := range names {
		switch name {
		case "x-amz-checksum-crc32":
			out[name] = crc32.NewIEEE()
		case "x-amz-checksum-crc32c":
			out[name] = crc32.New(crc32.MakeTable(crc32.Castagnoli))
		case "x-amz-checksum-sha1":
			out[name] = sha1.New()
		case "x-amz-checksum-sha256":
			out[name] = sha256.New()
		}
	}
	return out
}

// parseTrailerNames 解析 x-amz-trailer（可能是逗号分隔的多个值）。
func parseTrailerNames(v string) []string {
	if v == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(v, ",") {
		if name := strings.ToLower(strings.TrimSpace(part)); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// decodeBody returns the request body with aws-chunked encoding removed when
// needed and enforces the decoded content length.
//
// 判定必须同时看 Content-Encoding 和 payload hash：只看后者会把
// "Content-Encoding: aws-chunked 但 payload 未签" 的请求当成裸 body，
// 结果 chunk 元数据被原样写进对象。
func decodeBody(r io.Reader, a *authInfo, header httpHeader) (io.Reader, error) {
	decodedLen := int64(-1)
	if v := header.Get("X-Amz-Decoded-Content-Length"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return nil, errMalformedAuth.withMessage("Invalid X-Amz-Decoded-Content-Length.")
		}
		decodedLen = n
	}
	streaming := a != nil && a.Streaming
	awsChunked := strings.Contains(strings.ToLower(header.Get("Content-Encoding")), "aws-chunked")
	if !streaming && !awsChunked {
		if decodedLen >= 0 {
			return io.LimitReader(r, decodedLen), nil
		}
		return r, nil
	}
	verify := streaming && (a.PayloadHash == "STREAMING-AWS4-HMAC-SHA256-PAYLOAD" ||
		a.PayloadHash == "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER")
	return newChunkedReader(r, a, decodedLen, verify, parseTrailerNames(header.Get("X-Amz-Trailer"))), nil
}

// httpHeader lets both http.Request and tests provide header access.
type httpHeader interface {
	Get(string) string
}
