package hpp

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"hash"
	"html"
	"net/url"
	"runtime"
	"sort"
	"strings"

	"github.com/andybalholm/cascadia"
	xhtml "golang.org/x/net/html"
)

type htmlNodeRef struct {
	doc  uint64
	node *xhtml.Node
}

type htmlDoc struct {
	scope string
	root  *xhtml.Node
}

type Native struct {
	logs  *LogBuffer
	docs  map[uint64]htmlDoc
	nodes map[uint64]htmlNodeRef
	next  uint64
}

func NewNative(logs *LogBuffer) *Native {
	return &Native{logs: logs, docs: map[uint64]htmlDoc{}, nodes: map[uint64]htmlNodeRef{}}
}

func (n *Native) Clear(scope string) {
	for id, d := range n.docs {
		if d.scope == scope {
			delete(n.docs, id)
		}
	}
	for id, ref := range n.nodes {
		if _, ok := n.docs[ref.doc]; !ok {
			delete(n.nodes, id)
		}
	}
}

func (n *Native) Sync(op string, p Transfer, scope string) (Transfer, error) {
	v := toMap(p.JSON())
	if v == nil {
		v = map[string]any{}
	}
	stringArgOr := func(k string) (string, error) {
		s, ok := v[k].(string)
		if !ok {
			return "", Invalid("缺少文本参数 " + k)
		}
		return s, nil
	}
	bytesArg := func(k string) ([]byte, error) {
		f, ok := p.Field(k)
		if !ok {
			return nil, Invalid("缺少字节参数 " + k)
		}
		return f.Bytes()
	}
	switch op {
	case "env":
		platform := runtime.GOOS
		switch platform {
		case "darwin":
			platform = "macos"
		}
		return FromJSON(map[string]any{"platform": platform}), nil
	case "log":
		level := stringArg(v, "level")
		text := stringArg(v, "text")
		n.logs.Push(level, text, scope, nil)
		return Transfer{T: "null"}, nil
	case "codec.utf8Encode":
		text, err := stringArgOr("text")
		if err != nil {
			return Transfer{}, err
		}
		return Transfer{T: "bytes", V: []byte(text)}, nil
	case "codec.decodeText":
		data, err := bytesArg("data")
		if err != nil {
			return Transfer{}, err
		}
		label, err := stringArgOr("charset")
		if err != nil {
			return Transfer{}, err
		}
		text, err := decodeWithCharset(data, label)
		if err != nil {
			return Transfer{}, err
		}
		return FromJSON(text), nil
	case "codec.base64Encode":
		data, err := bytesArg("data")
		if err != nil {
			return Transfer{}, err
		}
		urlSafe := boolArg(v, "urlSafe", false)
		pad := boolArg(v, "pad", true)
		enc := base64.StdEncoding
		switch {
		case urlSafe && pad:
			enc = base64.URLEncoding
		case urlSafe && !pad:
			enc = base64.RawURLEncoding
		case !urlSafe && !pad:
			enc = base64.RawStdEncoding
		}
		return FromJSON(enc.EncodeToString(data)), nil
	case "codec.base64Decode":
		text, err := stringArgOr("text")
		if err != nil {
			return Transfer{}, err
		}
		cleaned := strings.NewReplacer("\n", "", "\r", "", " ", "", "-", "+", "_", "/").Replace(text)
		cleaned = strings.TrimRight(cleaned, "=")
		out, err := base64.RawStdEncoding.DecodeString(cleaned)
		if err != nil {
			return Transfer{}, Invalid("Base64 格式无效")
		}
		return Transfer{T: "bytes", V: out}, nil
	case "codec.hexEncode":
		data, err := bytesArg("data")
		if err != nil {
			return Transfer{}, err
		}
		return FromJSON(hex.EncodeToString(data)), nil
	case "codec.hexDecode":
		text, err := stringArgOr("text")
		if err != nil {
			return Transfer{}, err
		}
		if len(text)%2 != 0 {
			return Transfer{}, Invalid("十六进制长度无效")
		}
		for _, c := range text {
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return Transfer{}, Invalid("十六进制格式无效")
			}
		}
		out, err := hex.DecodeString(text)
		if err != nil {
			return Transfer{}, Invalid("十六进制格式无效")
		}
		return Transfer{T: "bytes", V: out}, nil
	case "crypto.randomUUID":
		return FromJSON(newUUID()), nil
	case "crypto.randomBytes":
		lengthF, ok := isFiniteNonNegativeAny(v["length"])
		if !ok || lengthF > 65536 {
			return Transfer{}, Invalid("随机字节长度无效")
		}
		b := make([]byte, int(lengthF))
		if _, err := rand.Read(b); err != nil {
			return Transfer{}, Internal("随机数生成失败")
		}
		return Transfer{T: "bytes", V: b}, nil
	case "crypto.digest":
		data, err := bytesArg("data")
		if err != nil {
			return Transfer{}, err
		}
		algo, err := stringArgOr("algorithm")
		if err != nil {
			return Transfer{}, err
		}
		h, err := newHash(algo)
		if err != nil {
			return Transfer{}, err
		}
		h.Write(data)
		return Transfer{T: "bytes", V: h.Sum(nil)}, nil
	case "crypto.hmac":
		key, err := bytesArg("key")
		if err != nil {
			return Transfer{}, err
		}
		data, err := bytesArg("data")
		if err != nil {
			return Transfer{}, err
		}
		algo, err := stringArgOr("algorithm")
		if err != nil {
			return Transfer{}, err
		}
		mac, err := newHmac(algo, key)
		if err != nil {
			return Transfer{}, err
		}
		mac.Write(data)
		return Transfer{T: "bytes", V: mac.Sum(nil)}, nil
	case "crypto.rsaEncrypt":
		return n.rsaEncrypt(v, p)
	case "crypto.aesEncrypt", "crypto.aesDecrypt":
		key, err := bytesArg("key")
		if err != nil {
			return Transfer{}, err
		}
		var iv, aad []byte
		if f, ok := p.Field("iv"); ok {
			iv, err = f.Bytes()
			if err != nil {
				return Transfer{}, err
			}
		}
		data, err := bytesArg("data")
		if err != nil {
			return Transfer{}, err
		}
		if f, ok := p.Field("aad"); ok {
			aad, err = f.Bytes()
			if err != nil {
				return Transfer{}, err
			}
		}
		out, err := aesTransform(v, key, iv, data, aad, strings.HasSuffix(op, "Encrypt"))
		if err != nil {
			return Transfer{}, err
		}
		return Transfer{T: "bytes", V: out}, nil
	case "url.parse", "url.set":
		return n.urlOp(op, v)
	case "url.queryParse":
		text, err := stringArgOr("text")
		if err != nil {
			return Transfer{}, err
		}
		pairs := [][]any{}
		if text != "" {
			for _, part := range strings.Split(text, "&") {
				if part == "" {
					continue
				}
				k, val, _ := strings.Cut(part, "=")
				dk, err := url.QueryUnescape(k)
				if err != nil {
					dk = k
				}
				dv, err := url.QueryUnescape(val)
				if err != nil {
					dv = val
				}
				pairs = append(pairs, []any{dk, dv})
			}
		}
		return FromJSON(pairs), nil
	case "url.queryEncode":
		arr, ok := toSlice(v["pairs"])
		if !ok {
			return Transfer{}, Invalid("查询参数无效")
		}
		var parts []string
		for _, item := range arr {
			pair, _ := toSlice(item)
			if len(pair) < 2 {
				continue
			}
			k, _ := pair[0].(string)
			val, _ := pair[1].(string)
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(val))
		}
		return FromJSON(strings.Join(parts, "&")), nil
	case "html.parse":
		return n.htmlParse(v, scope)
	case "html.node":
		return n.htmlNode(v, scope)
	default:
		return Transfer{}, NewError("UNSUPPORTED", fmt.Sprintf("宿主尚未实现 %s", op))
	}
}

func newHash(algo string) (hash.Hash, error) {
	switch algo {
	case "md5":
		return md5.New(), nil
	case "sha1":
		return sha1.New(), nil
	case "sha256":
		return sha256.New(), nil
	case "sha512":
		return sha512.New(), nil
	}
	return nil, Invalid("未知摘要算法")
}

func newHmac(algo string, key []byte) (hash.Hash, error) {
	switch algo {
	case "md5":
		return hmac.New(md5.New, key), nil
	case "sha1":
		return hmac.New(sha1.New, key), nil
	case "sha256":
		return hmac.New(sha256.New, key), nil
	case "sha512":
		return hmac.New(sha512.New, key), nil
	}
	return nil, Invalid("未知 HMAC 算法")
}

func (n *Native) rsaEncrypt(v map[string]any, p Transfer) (Transfer, error) {
	padding, _ := v["padding"].(string)
	if padding != "pkcs1" && padding != "oaep-sha1" && padding != "oaep-sha256" {
		return Transfer{}, Invalid("未知 RSA 填充方式")
	}
	field, ok := p.Field("data")
	if !ok || field.T != "bytes" {
		return Transfer{}, Invalid("RSA data 必须是 Uint8Array")
	}
	data, _ := field.V.([]byte)
	pemText, _ := v["publicKey"].(string)
	var pub *rsa.PublicKey
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return Transfer{}, Invalid("RSA 公钥无效：需要 1024–8192 位 SPKI 或 PKCS#1 PEM")
	}
	if parsed, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if key, ok := parsed.(*rsa.PublicKey); ok {
			pub = key
		}
	}
	if pub == nil {
		if key, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
			pub = key
		}
	}
	if pub == nil || pub.N.BitLen() < 1024 || pub.N.BitLen() > 8192 || pub.E < 3 {
		return Transfer{}, Invalid("RSA 公钥无效：需要 1024–8192 位 SPKI 或 PKCS#1 PEM")
	}
	var encrypted []byte
	var err error
	switch padding {
	case "pkcs1":
		encrypted, err = rsa.EncryptPKCS1v15(rand.Reader, pub, data)
	case "oaep-sha1":
		encrypted, err = rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, data, nil)
	case "oaep-sha256":
		encrypted, err = rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, data, nil)
	}
	if err != nil {
		return Transfer{}, Invalid("RSA 明文过长或参数无效")
	}
	return Transfer{T: "bytes", V: encrypted}, nil
}

func aesTransform(v map[string]any, key, iv, data, aad []byte, encrypt bool) ([]byte, error) {
	mode, _ := v["mode"].(string)
	bad := func() ([]byte, error) { return nil, Invalid("AES 参数、填充或认证标签无效") }
	if len(key) != 16 && len(key) != 24 && len(key) != 32 {
		return bad()
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return bad()
	}
	switch mode {
	case "gcm":
		if len(iv) != 12 {
			return bad()
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return bad()
		}
		if encrypt {
			out := gcm.Seal(nil, iv, data, aad)
			return out, nil
		}
		out, err := gcm.Open(nil, iv, data, aad)
		if err != nil {
			return bad()
		}
		return out, nil
	case "ctr":
		if len(iv) != 16 {
			return bad()
		}
		out := make([]byte, len(data))
		cipher.NewCTR(block, iv).XORKeyStream(out, data)
		return out, nil
	case "cbc", "ecb":
		if mode == "cbc" && len(iv) != 16 {
			return bad()
		}
		padding, _ := v["padding"].(string)
		if padding == "" {
			padding = "pkcs7"
		}
		if padding != "pkcs7" && padding != "none" {
			return bad()
		}
		if encrypt && padding == "pkcs7" {
			pad := aes.BlockSize - len(data)%aes.BlockSize
			data = append(data, bytes.Repeat([]byte{byte(pad)}, pad)...)
		}
		if len(data)%aes.BlockSize != 0 {
			return bad()
		}
		out := append([]byte(nil), data...)
		var previous []byte
		if mode == "cbc" {
			previous = append([]byte(nil), iv...)
		}
		for off := 0; off < len(out); off += aes.BlockSize {
			chunk := out[off : off+aes.BlockSize]
			original := append([]byte(nil), chunk...)
			if encrypt {
				if mode == "cbc" {
					for i := range chunk {
						chunk[i] ^= previous[i]
					}
				}
				block.Encrypt(chunk, chunk)
				if mode == "cbc" {
					previous = append([]byte(nil), chunk...)
				}
			} else {
				block.Decrypt(chunk, chunk)
				if mode == "cbc" {
					for i := range chunk {
						chunk[i] ^= previous[i]
					}
					previous = original
				}
			}
		}
		if !encrypt && padding == "pkcs7" {
			if len(out) == 0 {
				return bad()
			}
			pad := int(out[len(out)-1])
			if pad == 0 || pad > aes.BlockSize || len(out) < pad {
				return bad()
			}
			for _, b := range out[len(out)-pad:] {
				if int(b) != pad {
					return bad()
				}
			}
			out = out[:len(out)-pad]
		}
		return out, nil
	default:
		return bad()
	}
}

func urlParts(u *url.URL) map[string]any {
	u2 := *u
	if u2.Path == "" && u2.Host != "" {
		u2.Path = "/"
	}
	origin := ""
	if u2.Scheme != "" && u2.Host != "" {
		origin, _ = originOf(u2.String())
	}
	search := ""
	if u2.RawQuery != "" {
		search = "?" + u2.RawQuery
	}
	hash := ""
	if u2.Fragment != "" {
		hash = "#" + u2.EscapedFragment()
	}
	password := ""
	username := ""
	if u2.User != nil {
		username = u2.User.Username()
		password, _ = u2.User.Password()
	}
	port := u2.Port()
	hostname := u2.Hostname()
	host := hostname
	if port != "" {
		host = hostname + ":" + port
	}
	return map[string]any{
		"href":     u2.String(),
		"origin":   origin,
		"protocol": u2.Scheme + ":",
		"username": username,
		"password": password,
		"hostname": hostname,
		"host":     host,
		"port":     port,
		"pathname": u2.Path,
		"search":   search,
		"hash":     hash,
	}
}

func (n *Native) urlOp(op string, v map[string]any) (Transfer, error) {
	var u *url.URL
	var err error
	if op == "url.parse" {
		input, _ := v["input"].(string)
		if base, ok := v["base"].(string); ok {
			baseURL, baseErr := url.Parse(base)
			ref, refErr := url.Parse(input)
			if baseErr != nil || refErr != nil {
				return Transfer{}, Invalid("URL 无效")
			}
			u = baseURL.ResolveReference(ref)
		} else {
			u, err = url.Parse(input)
			if err != nil {
				return Transfer{}, Invalid("URL 无效")
			}
		}
		if u.Scheme == "" {
			return Transfer{}, Invalid("需要绝对资源地址")
		}
		return FromJSON(urlParts(u)), nil
	}
	raw, _ := v["url"].(string)
	u, err = url.Parse(raw)
	if err != nil {
		return Transfer{}, Invalid("URL 无效")
	}
	val, _ := v["value"].(string)
	switch v["key"] {
	case "href":
		u, err = url.Parse(val)
		if err != nil {
			return Transfer{}, Invalid("URL 无效")
		}
	case "pathname":
		u.Path = val
	case "search":
		u.RawQuery = strings.TrimPrefix(val, "?")
	case "hash":
		u.Fragment = strings.TrimPrefix(val, "#")
	case "protocol":
		u.Scheme = strings.TrimRight(val, ":")
	case "hostname":
		u.Host = val
		if p := u.Port(); p != "" {
			u.Host = net_JoinHostPort(val, p)
		}
	case "host":
		other, parseErr := url.Parse(u.Scheme + "://" + val)
		if parseErr != nil || other.Hostname() == "" {
			return Transfer{}, Invalid("host 无效")
		}
		u.Host = other.Host
	case "port":
		if val == "" {
			u.Host = u.Hostname()
		} else {
			if _, parseErr := url.Parse(u.Scheme + "://" + u.Hostname() + ":" + val); parseErr == nil && isDigits(val) {
				u.Host = net_JoinHostPort(u.Hostname(), val)
			}
		}
	case "username":
		if u.User == nil {
			u.User = url.User(val)
		} else {
			pass, has := u.User.Password()
			if has {
				u.User = url.UserPassword(val, pass)
			} else {
				u.User = url.User(val)
			}
		}
	case "password":
		username := ""
		if u.User != nil {
			username = u.User.Username()
		}
		u.User = url.UserPassword(username, val)
	default:
		return Transfer{}, Invalid("URL 属性无效")
	}
	return FromJSON(urlParts(u)), nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func net_JoinHostPort(host, port string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func nodeText(n *xhtml.Node) string {
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if node.Type == xhtml.TextNode {
			b.WriteString(node.Data)
			b.WriteByte(' ')
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return collapseWhitespace(b.String())
}

func nodeOwnText(n *xhtml.Node) string {
	var parts []string
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == xhtml.TextNode {
			parts = append(parts, c.Data)
		}
	}
	return collapseWhitespace(strings.Join(parts, " "))
}

func renderHTML(n *xhtml.Node) string {
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		_ = xhtml.Render(&b, c)
	}
	return b.String()
}

func renderOuterHTML(n *xhtml.Node) string {
	var b strings.Builder
	_ = xhtml.Render(&b, n)
	return b.String()
}

func nodeName(n *xhtml.Node) string {
	if n.Type == xhtml.DocumentNode {
		return "#document"
	}
	return n.Data
}

func (n *Native) htmlParse(v map[string]any, scope string) (Transfer, error) {
	if scope == "" {
		return Transfer{}, NewError("UNSUPPORTED", "HTML 解析需要活动调用")
	}
	text, _ := v["html"].(string)
	if len(text) > 8*1024*1024 || len(n.docs) >= 16 {
		return Transfer{}, Invalid("HTML 资源预算超限")
	}
	root, err := xhtml.Parse(strings.NewReader(text))
	if err != nil {
		return Transfer{}, Invalid("HTML 解析失败")
	}
	n.next++
	docID := n.next
	n.docs[docID] = htmlDoc{scope: scope, root: root}
	n.next++
	handle := n.next
	n.nodes[handle] = htmlNodeRef{doc: docID, node: root}
	return FromJSON(handle), nil
}

func (n *Native) htmlNode(v map[string]any, scope string) (Transfer, error) {
	handleF, ok := isFiniteNonNegativeAny(v["handle"])
	if !ok {
		return Transfer{}, Invalid("节点句柄无效")
	}
	handle := uint64(handleF)
	ref, ok := n.nodes[handle]
	if !ok {
		return Transfer{}, Invalid("节点句柄已失效")
	}
	doc, ok := n.docs[ref.doc]
	if !ok {
		return Transfer{}, Invalid("文档已失效")
	}
	if doc.scope != scope {
		return Transfer{}, Invalid("节点不得跨调用使用")
	}
	op, _ := v["op"].(string)
	var selected []*xhtml.Node
	var result any
	switch op {
	case "tag":
		result = nodeName(ref.node)
	case "text":
		result = nodeText(ref.node)
	case "ownText":
		result = nodeOwnText(ref.node)
	case "attr":
		name, _ := v["name"].(string)
		found := false
		for _, a := range ref.node.Attr {
			if a.Key == name {
				result = a.Val
				found = true
				break
			}
		}
		if !found {
			result = nil
		}
	case "attrs":
		attrs := map[string]any{}
		for _, a := range ref.node.Attr {
			attrs[a.Key] = a.Val
		}
		result = attrs
	case "html":
		result = renderHTML(ref.node)
	case "outerHtml":
		result = renderOuterHTML(ref.node)
	case "select":
		selector, _ := v["selector"].(string)
		sel, err := cascadia.Parse(selector)
		if err != nil {
			return Transfer{}, Invalid("CSS 选择器无效")
		}
		selected = cascadia.QueryAll(ref.node, sel)
	case "children":
		for c := ref.node.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == xhtml.ElementNode {
				selected = append(selected, c)
			}
		}
	case "parent":
		if ref.node.Parent != nil {
			selected = []*xhtml.Node{ref.node.Parent}
		}
	default:
		return Transfer{}, Invalid("节点操作无效")
	}
	if selected != nil || op == "select" || op == "children" || op == "parent" {
		handles := make([]any, 0, len(selected))
		for _, node := range selected {
			n.next++
			n.nodes[n.next] = htmlNodeRef{doc: ref.doc, node: node}
			handles = append(handles, n.next)
		}
		if op == "parent" {
			if len(handles) == 0 {
				return FromJSON(nil), nil
			}
			return FromJSON(handles[0]), nil
		}
		return FromJSON(handles), nil
	}
	return FromJSON(result), nil
}

var _ = html.EscapeString
var _ = sort.Strings
