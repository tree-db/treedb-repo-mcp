package extract

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"os"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

type htmlExtractResult struct {
	Title     string
	Author    string
	Text      string
	Outline   []OutlineNode
	Truncated bool
}

func (e *RichDocExtractor) extractHTMLFile(ctx context.Context, f *os.File, maxInput int64, opts ExtractOptions) (*ExtractedDoc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxInput+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxInput {
		return nil, fmt.Errorf("%w: html input size exceeds cap %d", ErrRichDocLimitExceeded, maxInput)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, ErrEmptyRichDoc
	}
	res := extractHTMLContent(raw, 1, opts.EffectiveMaxExtractedBytes())
	if strings.TrimSpace(res.Text) == "" {
		return nil, ErrEmptyRichDoc
	}
	return &ExtractedDoc{
		Title:     res.Title,
		Author:    res.Author,
		PageCount: 1,
		Pages: []ExtractedPage{{
			PageNum:   1,
			PageLabel: "1",
			Text:      res.Text,
		}},
		Outline:   res.Outline,
		Truncated: res.Truncated,
	}, nil
}

func (e *RichDocExtractor) extractEPUB(ctx context.Context, f *os.File, size int64, opts ExtractOptions) (*ExtractedDoc, error) {
	zr, err := openBoundedZip(f, size, e.effectiveMaxZipEntries(), e.effectiveMaxZipEntryBytes(), e.effectiveMaxZipTotalBytes())
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()

	if encXML, hasEnc, rErr := zr.readEntry(ctx, "META-INF/encryption.xml"); rErr != nil {
		return nil, rErr
	} else if hasEnc && isEPUBContentEncrypted(encXML) {
		return nil, fmt.Errorf("%w: epub contains DRM-encrypted content", ErrEncryptedRichDoc)
	}

	containerXML, ok, err := zr.readEntry(ctx, "META-INF/container.xml")
	if err != nil {
		return nil, err
	}
	if !ok || len(containerXML) == 0 {
		return nil, fmt.Errorf("%w: epub missing META-INF/container.xml", ErrCorruptRichDoc)
	}

	opfPath, err := parseEPUBContainerOPFPath(containerXML)
	if err != nil {
		return nil, err
	}
	opfXML, ok, err := zr.readEntry(ctx, opfPath)
	if err != nil {
		return nil, err
	}
	if !ok || len(opfXML) == 0 {
		return nil, fmt.Errorf("%w: epub missing OPF package %q", ErrCorruptRichDoc, opfPath)
	}

	title, author, spinePaths, err := parseEPUBPackageOPF(opfXML, path.Dir(opfPath))
	if err != nil {
		return nil, err
	}
	if len(spinePaths) == 0 {
		return nil, ErrEmptyRichDoc
	}

	maxPages := opts.EffectiveMaxPages()
	maxBytes := opts.EffectiveMaxExtractedBytes()

	var pages []ExtractedPage
	var outline []OutlineNode
	var totalBytes int64
	truncated := false

	for _, chPath := range spinePaths {
		if len(pages) >= maxPages || totalBytes >= maxBytes {
			truncated = true
			break
		}
		chBytes, found, rErr := zr.readEntry(ctx, chPath)
		if rErr != nil {
			return nil, rErr
		}
		if !found || len(chBytes) == 0 {
			continue
		}
		pageNum := len(pages) + 1
		remBudget := maxBytes - totalBytes
		res := extractHTMLContent(chBytes, pageNum, remBudget)
		if res.Truncated {
			truncated = true
		}

		chapterTitle := ""
		if len(res.Outline) > 0 && strings.TrimSpace(res.Outline[0].Title) != "" {
			chapterTitle = strings.TrimSpace(res.Outline[0].Title)
		} else if strings.TrimSpace(res.Title) != "" {
			chapterTitle = strings.TrimSpace(res.Title)
		} else {
			chapterTitle = fmt.Sprintf("Chapter %d", pageNum)
		}

		pageLabel := chapterTitle
		if utf8.RuneCountInString(pageLabel) > 80 {
			pageLabel = fmt.Sprintf("Chapter %d", pageNum)
		}

		pages = append(pages, ExtractedPage{
			PageNum:   pageNum,
			PageLabel: pageLabel,
			Text:      res.Text,
		})
		outline = append(outline, OutlineNode{
			Title: chapterTitle,
			Level: 1,
			Page:  pageNum,
		})
		for _, node := range res.Outline {
			if strings.EqualFold(strings.TrimSpace(node.Title), chapterTitle) && node.Level == 1 {
				continue
			}
			lvl := node.Level + 1
			if lvl > 3 {
				lvl = 3
			}
			outline = append(outline, OutlineNode{
				Title: node.Title,
				Level: lvl,
				Page:  pageNum,
			})
		}
		totalBytes += int64(len(res.Text))
	}

	return &ExtractedDoc{
		Title:     title,
		Author:    author,
		PageCount: len(pages),
		Pages:     pages,
		Outline:   outline,
		Truncated: truncated,
	}, nil
}

// isEPUBContentEncrypted inspects META-INF/encryption.xml and returns true if
// any EncryptedData entry encrypts non-font content (font obfuscation via IDPF
// or Adobe font-mangling URIs is benign and ignored).
func isEPUBContentEncrypted(encXML []byte) bool {
	dec := newSafeXMLDecoder(encXML)
	inEncData := false
	alg := ""
	uri := ""
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "EncryptedData":
				inEncData = true
				alg = ""
				uri = ""
			case "EncryptionMethod":
				if inEncData {
					for _, a := range t.Attr {
						if a.Name.Local == "Algorithm" {
							alg = strings.ToLower(strings.TrimSpace(a.Value))
						}
					}
				}
			case "CipherReference":
				if inEncData {
					for _, a := range t.Attr {
						if a.Name.Local == "URI" {
							uri = strings.ToLower(strings.TrimSpace(a.Value))
						}
					}
				}
			}
		case xml.EndElement:
			if t.Name.Local == "EncryptedData" && inEncData {
				inEncData = false
				isFontObfuscation := strings.Contains(alg, "embedding") || strings.Contains(alg, "font")
				isFontFile := strings.HasSuffix(uri, ".otf") || strings.HasSuffix(uri, ".ttf") || strings.HasSuffix(uri, ".woff") || strings.HasSuffix(uri, ".woff2")
				if !isFontObfuscation && !isFontFile {
					return true
				}
			}
		}
	}
	return false
}

func parseEPUBContainerOPFPath(containerXML []byte) (string, error) {
	dec := newSafeXMLDecoder(containerXML)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("%w: parse META-INF/container.xml: %v", ErrCorruptRichDoc, err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(se.Name.Local, "rootfile") {
			continue
		}
		for _, a := range se.Attr {
			if strings.EqualFold(a.Name.Local, "full-path") && strings.TrimSpace(a.Value) != "" {
				return cleanZipEntryName(a.Value), nil
			}
		}
	}
	return "", fmt.Errorf("%w: META-INF/container.xml missing rootfile full-path", ErrCorruptRichDoc)
}

func parseEPUBPackageOPF(opfXML []byte, opfDir string) (title, author string, spinePaths []string, err error) {
	dec := newSafeXMLDecoder(opfXML)
	manifest := make(map[string]string)
	var spineIDs []string
	curMeta := ""
	var metaBuf strings.Builder

	for {
		tok, tErr := dec.Token()
		if errors.Is(tErr, io.EOF) {
			break
		}
		if tErr != nil {
			return "", "", nil, fmt.Errorf("%w: parse epub OPF: %v", ErrCorruptRichDoc, tErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch strings.ToLower(t.Name.Local) {
			case "title", "creator":
				curMeta = strings.ToLower(t.Name.Local)
				metaBuf.Reset()
			case "item":
				var id, href string
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "id":
						id = a.Value
					case "href":
						href = a.Value
					}
				}
				if id != "" && href != "" {
					manifest[id] = href
				}
			case "itemref":
				for _, a := range t.Attr {
					if strings.EqualFold(a.Name.Local, "idref") && strings.TrimSpace(a.Value) != "" {
						spineIDs = append(spineIDs, strings.TrimSpace(a.Value))
					}
				}
			}
		case xml.CharData:
			if curMeta != "" {
				metaBuf.Write(t)
			}
		case xml.EndElement:
			local := strings.ToLower(t.Name.Local)
			if local == curMeta {
				val := strings.TrimSpace(metaBuf.String())
				if curMeta == "title" && title == "" {
					title = val
				} else if curMeta == "creator" && author == "" {
					author = val
				}
				curMeta = ""
				metaBuf.Reset()
			}
		}
	}

	if opfDir == "." {
		opfDir = ""
	}
	for _, idref := range spineIDs {
		href, ok := manifest[idref]
		if !ok {
			continue
		}
		if u, uErr := url.PathUnescape(href); uErr == nil {
			href = u
		}
		spinePaths = append(spinePaths, resolveZipRelativePath(opfDir, href))
	}
	return title, author, spinePaths, nil
}

// extractHTMLContent implements a pure-Go streaming HTML tokenizer and
// structured extractor (no external HTML parser deps). It strips script/style/
// noscript/svg/template blocks, decodes HTML entities via html.UnescapeString,
// extracts <title> and <meta name="author">, promotes <h1>..<h3> to OutlineNode,
// converts <table> to Markdown pipe tables, and emits <caption>/<figcaption> as
// clean line-start Table:/Figure: lines for downstream caption indexing.
func extractHTMLContent(raw []byte, pageNum int, maxBytes int64) htmlExtractResult {
	var res htmlExtractResult
	if maxBytes <= 0 {
		maxBytes = DefaultMaxExtractedBytes
	}

	var out strings.Builder
	var titleBuf strings.Builder
	var headingBuf strings.Builder
	var captionBuf strings.Builder
	var preBuf strings.Builder

	inTitle := false
	headingLevel := 0
	inCaption := false
	inFigCaption := false
	inPre := false

	tableDepth := 0
	var tableCaption string
	var tableRows [][]string
	var tableBytes int64
	var curRow []string
	var cellBuf strings.Builder
	inCell := false

	appendBlockForce := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		out.WriteString(s)
		if int64(out.Len()) >= maxBytes {
			res.Truncated = true
		}
	}

	appendBlock := func(s string) {
		if res.Truncated {
			return
		}
		appendBlockForce(s)
	}

	flushPendingTable := func() {
		if inCell {
			cellText := collapseInlineSpaces(cellBuf.String())
			cellBuf.Reset()
			inCell = false
			if cellText != "" && (int64(out.Len())+tableBytes < maxBytes || (len(tableRows) == 0 && len(curRow) == 0)) {
				curRow = append(curRow, cellText)
				tableBytes += int64(len(cellText)) + 3
			}
		}
		if len(curRow) > 0 {
			tableRows = append(tableRows, curRow)
			curRow = nil
		}
		if tableCaption != "" {
			if int64(out.Len()) < maxBytes {
				appendBlockForce(tableCaption)
			}
			tableCaption = ""
		}
		if len(tableRows) > 0 {
			rem := maxBytes - int64(out.Len())
			if rem > 0 {
				md, tblTrunc := formatMarkdownTableBounded(tableRows, rem)
				if md != "" {
					appendBlockForce(md)
				}
				if tblTrunc {
					res.Truncated = true
				}
			} else {
				res.Truncated = true
			}
			tableRows = nil
		}
		tableBytes = 0
	}

	flushCell := func() {
		if !inCell {
			return
		}
		cellText := collapseInlineSpaces(cellBuf.String())
		cellBuf.Reset()
		inCell = false
		if int64(out.Len())+tableBytes < maxBytes {
			curRow = append(curRow, cellText)
			tableBytes += int64(len(cellText)) + 3
		} else {
			res.Truncated = true
		}
	}
	separateCellBlock := func() {
		if inCell && cellBuf.Len() > 0 {
			if int64(out.Len())+tableBytes+int64(cellBuf.Len()) < maxBytes {
				cellBuf.WriteByte(' ')
			} else {
				res.Truncated = true
			}
		}
	}

	var paraBuf strings.Builder
	flushPara := func() {
		txt := collapseInlineSpaces(paraBuf.String())
		paraBuf.Reset()
		if txt != "" {
			appendBlock(txt)
		}
	}

	sliceUTF8Prefix := func(s string, maxLen int64) string {
		if maxLen <= 0 {
			return ""
		}
		if int64(len(s)) <= maxLen {
			return s
		}
		cut := int(maxLen)
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}

	sliceUTF8BytesPrefix := func(b []byte, maxLen int64) []byte {
		if maxLen <= 0 {
			return nil
		}
		if int64(len(b)) <= maxLen {
			return b
		}
		cut := int(maxLen)
		for cut > 0 && !utf8.RuneStart(b[cut]) {
			cut--
		}
		return b[:cut]
	}

	writeBoundedText := func(dst *strings.Builder, rawBytes []byte, rem int64, markTruncated bool) {
		const (
			minChunkBytes = 512
			maxChunkBytes = 16 * 1024
			maxEntityLen  = 32
		)
		for len(rawBytes) > 0 {
			chunkLimit := int64(minChunkBytes)
			if rem > 0 {
				if want := rem*6 + 64; want > chunkLimit {
					chunkLimit = want
				}
			}
			if chunkLimit > maxChunkBytes {
				chunkLimit = maxChunkBytes
			}

			chunk := rawBytes
			if int64(len(chunk)) > chunkLimit {
				chunk = sliceUTF8BytesPrefix(chunk, chunkLimit)
				// Avoid splitting an HTML entity (&name; / &#123; / &#x1f;)
				// across chunk boundaries so entities always decode cleanly.
				scanStart := len(chunk) - maxEntityLen
				if scanStart < 0 {
					scanStart = 0
				}
				for j := len(chunk) - 1; j >= scanStart; j-- {
					b := chunk[j]
					if b == ';' || b == ' ' || b == '\t' || b == '\n' || b == '\r' {
						break
					}
					if b == '&' {
						if j > 0 {
							chunk = chunk[:j]
						}
						break
					}
				}
			}
			rawBytes = rawBytes[len(chunk):]

			decoded := html.UnescapeString(string(chunk))
			if dst != &preBuf {
				firstRune, _ := utf8.DecodeRuneInString(decoded)
				lastRune, _ := utf8.DecodeLastRuneInString(decoded)
				leadingSpace := len(decoded) > 0 && unicode.IsSpace(firstRune)
				trailingSpace := len(decoded) > 0 && unicode.IsSpace(lastRune)
				collapsed := collapseInlineSpaces(decoded)
				dstEndsSpace := false
				if dst.Len() > 0 {
					last := dst.String()[dst.Len()-1]
					dstEndsSpace = last == ' ' || last == '\n'
				}
				if collapsed == "" {
					if leadingSpace && dst.Len() > 0 && !dstEndsSpace && rem > 0 {
						decoded = " "
					} else {
						decoded = ""
					}
				} else {
					var sb strings.Builder
					if leadingSpace && dst.Len() > 0 && !dstEndsSpace {
						sb.WriteByte(' ')
					}
					sb.WriteString(collapsed)
					if trailingSpace {
						sb.WriteByte(' ')
					}
					decoded = sb.String()
				}
			}
			if decoded == "" {
				continue
			}
			if rem <= 0 {
				if markTruncated {
					res.Truncated = true
				}
				return
			}
			if int64(len(decoded)) > rem {
				if dst != &preBuf && int64(len(decoded)) == rem+1 && decoded[len(decoded)-1] == ' ' {
					decoded = decoded[:len(decoded)-1]
					dst.WriteString(decoded)
					rem = 0
					continue
				}
				decoded = sliceUTF8Prefix(decoded, rem)
				dst.WriteString(decoded)
				if markTruncated {
					res.Truncated = true
				}
				return
			}
			dst.WriteString(decoded)
			rem -= int64(len(decoded))
		}
	}

	appendText := func(rawBytes []byte) {
		if len(rawBytes) == 0 || res.Truncated {
			return
		}
		switch {
		case inTitle:
			const maxTitleBuf = 4096
			writeBoundedText(&titleBuf, rawBytes, maxTitleBuf-int64(titleBuf.Len()), false)
		case headingLevel > 0:
			rem := maxBytes - int64(out.Len()+headingBuf.Len())
			writeBoundedText(&headingBuf, rawBytes, rem, true)
		case inCaption || inFigCaption:
			const maxCapBuf = 4096
			writeBoundedText(&captionBuf, rawBytes, maxCapBuf-int64(captionBuf.Len()), false)
		case inPre:
			rem := maxBytes - int64(out.Len()+preBuf.Len())
			writeBoundedText(&preBuf, rawBytes, rem, true)
		case tableDepth == 1 && inCell:
			rem := maxBytes - (int64(out.Len()) + tableBytes + int64(cellBuf.Len()))
			writeBoundedText(&cellBuf, rawBytes, rem, true)
		default:
			rem := maxBytes - int64(out.Len()+paraBuf.Len())
			writeBoundedText(&paraBuf, rawBytes, rem, true)
			if res.Truncated && paraBuf.Len() > 0 {
				txt := collapseInlineSpaces(paraBuf.String())
				paraBuf.Reset()
				if txt != "" {
					appendBlockForce(txt)
				}
			}
		}
	}

	n := len(raw)
	for i := 0; i < n && !res.Truncated; {
		lt := bytes.IndexByte(raw[i:], '<')
		if lt < 0 {
			appendText(raw[i:])
			break
		}
		if lt > 0 {
			appendText(raw[i : i+lt])
		}
		i += lt

		// Comment <!-- ... -->
		if i+4 <= n && bytes.Equal(raw[i:i+4], []byte("<!--")) {
			end := bytes.Index(raw[i+4:], []byte("-->"))
			if end < 0 {
				break
			}
			i = i + 4 + end + 3
			continue
		}
		// CDATA <![CDATA[ ... ]]>
		if i+9 <= n && bytes.Equal(raw[i:i+9], []byte("<![CDATA[")) {
			end := bytes.Index(raw[i+9:], []byte("]]>"))
			if end < 0 {
				appendText(raw[i+9:])
				break
			}
			appendText(raw[i+9 : i+9+end])
			i = i + 9 + end + 3
			continue
		}
		// Declaration or processing instruction <!...> / <?...>
		if i+1 < n && (raw[i+1] == '!' || raw[i+1] == '?') {
			gt := bytes.IndexByte(raw[i:], '>')
			if gt < 0 {
				break
			}
			i += gt + 1
			continue
		}

		// Literal '<' in text (e.g. "2 < 3") does not start an HTML tag; emit it
		// as text instead of consuming content up to a later '>'.
		if !isHTMLTagStart(raw, i) {
			appendText([]byte("<"))
			i++
			continue
		}

		// Parse start or end tag safely (respecting quoted attribute values).
		tagEnd := findHTMLTagEnd(raw, i)
		if tagEnd < 0 {
			appendText(raw[i:])
			break
		}
		tagContent := raw[i+1 : tagEnd]
		i = tagEnd + 1

		tagName, isEnd, isSelfClosing, attrBytes := parseHTMLTag(tagContent)
		if tagName == "" {
			continue
		}

		// Raw-text skip elements: consume until matching </tagName>.
		if !isEnd && !isSelfClosing && isHTMLSkipTag(tagName) {
			i = skipHTMLRawElement(raw, i, tagName)
			continue
		}

		if isEnd {
			switch tagName {
			case "title":
				if inTitle {
					if res.Title == "" {
						res.Title = collapseInlineSpaces(titleBuf.String())
					}
					titleBuf.Reset()
					inTitle = false
				}
			case "h1", "h2", "h3", "h4", "h5", "h6":
				if headingLevel > 0 {
					hText := collapseInlineSpaces(headingBuf.String())
					headingBuf.Reset()
					if hText != "" {
						if res.Truncated {
							appendBlockForce(strings.Repeat("#", headingLevel) + " " + hText)
						} else {
							appendBlock(strings.Repeat("#", headingLevel) + " " + hText)
						}
						if headingLevel <= 3 {
							res.Outline = append(res.Outline, OutlineNode{
								Title: hText,
								Level: headingLevel,
								Page:  pageNum,
							})
						}
					}
					headingLevel = 0
				} else if tableDepth == 1 {
					separateCellBlock()
				}
			case "caption":
				if inCaption {
					capText := collapseInlineSpaces(captionBuf.String())
					captionBuf.Reset()
					inCaption = false
					if capText != "" {
						formatted := formatCaptionLine("Table", capText)
						if tableDepth == 1 {
							tableCaption = formatted
						} else {
							appendBlock(formatted)
						}
					}
				}
			case "figcaption":
				if inFigCaption {
					capText := collapseInlineSpaces(captionBuf.String())
					captionBuf.Reset()
					inFigCaption = false
					if capText != "" {
						flushPara()
						appendBlock(formatCaptionLine("Figure", capText))
					}
				}
			case "pre":
				if inPre {
					code := strings.Trim(preBuf.String(), "\r\n")
					preBuf.Reset()
					inPre = false
					if code != "" {
						if res.Truncated {
							appendBlockForce("```\n" + code + "\n```")
						} else {
							appendBlock("```\n" + code + "\n```")
						}
					}
				} else if tableDepth == 1 {
					separateCellBlock()
				}
			case "td", "th":
				if tableDepth == 1 {
					flushCell()
				}
			case "tr":
				if tableDepth == 1 {
					flushCell()
					if len(curRow) > 0 {
						tableRows = append(tableRows, curRow)
						curRow = nil
					}
				}
			case "table":
				if tableDepth == 1 {
					flushPendingTable()
				}
				if tableDepth > 0 {
					tableDepth--
				}
			case "p", "div", "section", "article", "header", "footer", "main", "aside", "blockquote", "li", "dt", "dd", "figure":
				if tableDepth == 0 {
					flushPara()
				} else if tableDepth == 1 {
					separateCellBlock()
				}
			}
			continue
		}

		// Start tag handling.
		switch tagName {
		case "title":
			if !isSelfClosing {
				inTitle = true
				titleBuf.Reset()
			}
		case "meta":
			if res.Author == "" && len(attrBytes) > 0 {
				nameAttr, contentAttr := extractHTMLMetaAuthor(attrBytes)
				if nameAttr != "" && contentAttr != "" {
					res.Author = collapseInlineSpaces(contentAttr)
				}
			}
		case "h1", "h2", "h3", "h4", "h5", "h6":
			if tableDepth == 0 {
				flushPara()
				headingLevel = int(tagName[1] - '0')
				headingBuf.Reset()
			} else if tableDepth == 1 {
				separateCellBlock()
			}
		case "caption":
			if !isSelfClosing {
				inCaption = true
				captionBuf.Reset()
			}
		case "figcaption":
			if !isSelfClosing {
				flushPara()
				inFigCaption = true
				captionBuf.Reset()
			}
		case "pre":
			if !isSelfClosing && tableDepth == 0 {
				flushPara()
				inPre = true
				preBuf.Reset()
			} else if tableDepth == 1 {
				separateCellBlock()
			}
		case "table":
			if tableDepth == 0 {
				flushPara()
				tableRows = nil
				tableBytes = 0
				tableCaption = ""
			}
			if !isSelfClosing {
				tableDepth++
			}
		case "tr":
			if tableDepth == 1 {
				flushCell()
				if len(curRow) > 0 {
					tableRows = append(tableRows, curRow)
				}
				curRow = nil
			}
		case "td", "th":
			if tableDepth == 1 {
				flushCell()
				if !res.Truncated {
					inCell = true
				}
			}
		case "br":
			switch {
			case inTitle:
				if titleBuf.Len() > 0 && titleBuf.Len() < 4096 {
					titleBuf.WriteByte(' ')
				}
			case headingLevel > 0:
				if headingBuf.Len() > 0 {
					if int64(out.Len()+headingBuf.Len()) < maxBytes {
						headingBuf.WriteByte(' ')
					} else {
						res.Truncated = true
					}
				}
			case inCaption || inFigCaption:
				if captionBuf.Len() > 0 && captionBuf.Len() < 4096 {
					captionBuf.WriteByte(' ')
				}
			case tableDepth == 1 && inCell:
				if int64(out.Len())+tableBytes+int64(cellBuf.Len()) < maxBytes {
					cellBuf.WriteByte(' ')
				} else {
					res.Truncated = true
				}
			case inPre:
				if int64(out.Len()+preBuf.Len()) < maxBytes {
					preBuf.WriteByte('\n')
				} else {
					res.Truncated = true
				}
			default:
				if int64(out.Len()+paraBuf.Len()) < maxBytes {
					paraBuf.WriteByte('\n')
				} else {
					res.Truncated = true
				}
			}
		case "hr":
			if tableDepth == 0 {
				flushPara()
			} else if tableDepth == 1 {
				separateCellBlock()
			}
		case "li":
			if tableDepth == 0 {
				flushPara()
				paraBuf.WriteString("- ")
			} else if tableDepth == 1 {
				separateCellBlock()
			}
		case "p", "div", "section", "article", "header", "footer", "main", "aside", "blockquote", "dt", "dd", "figure":
			if tableDepth == 0 {
				flushPara()
			} else if tableDepth == 1 {
				separateCellBlock()
			}
		}
	}

	if headingLevel > 0 && headingBuf.Len() > 0 {
		hText := collapseInlineSpaces(headingBuf.String())
		headingBuf.Reset()
		if hText != "" {
			appendBlockForce(strings.Repeat("#", headingLevel) + " " + hText)
			if headingLevel <= 3 {
				res.Outline = append(res.Outline, OutlineNode{
					Title: hText,
					Level: headingLevel,
					Page:  pageNum,
				})
			}
		}
		headingLevel = 0
	}
	if inPre && preBuf.Len() > 0 {
		code := strings.Trim(preBuf.String(), "\r\n")
		preBuf.Reset()
		inPre = false
		if code != "" {
			appendBlockForce("```\n" + code + "\n```")
		}
	}
	if tableDepth > 0 || len(tableRows) > 0 || len(curRow) > 0 || inCell {
		flushPendingTable()
	}
	flushPara()
	res.Text = strings.TrimSpace(out.String())
	return res
}

func formatCaptionLine(kind, text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	lowerKind := strings.ToLower(kind)
	if strings.HasPrefix(lower, lowerKind+":") || strings.HasPrefix(lower, lowerKind+" ") {
		return trimmed
	}
	if lowerKind == "figure" && (strings.HasPrefix(lower, "fig.") || strings.HasPrefix(lower, "fig ")) {
		return trimmed
	}
	return kind + ": " + trimmed
}

func isHTMLSkipTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "template":
		return true
	default:
		return false
	}
}

func findHTMLTagEnd(raw []byte, start int) int {
	var quote byte
	for i := start + 1; i < len(raw); i++ {
		c := raw[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

func parseHTMLTag(content []byte) (name string, isEnd bool, isSelfClosing bool, attrs []byte) {
	c := bytes.TrimSpace(content)
	if len(c) == 0 {
		return "", false, false, nil
	}
	if c[0] == '/' {
		isEnd = true
		c = bytes.TrimSpace(c[1:])
	}
	if !isEnd && len(c) > 0 && c[len(c)-1] == '/' {
		isSelfClosing = true
		c = bytes.TrimSpace(c[:len(c)-1])
	}
	endName := 0
	for endName < len(c) {
		ch := c[endName]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '/' {
			break
		}
		endName++
	}
	if endName == 0 {
		return "", false, false, nil
	}
	name = strings.ToLower(string(c[:endName]))
	attrs = bytes.TrimSpace(c[endName:])
	return name, isEnd, isSelfClosing, attrs
}

// skipHTMLRawElement scans forward from pos past the matching </tagName>,
// supporting nested tags for <svg>/<template>/<noscript> and raw-text scanning
// for <script>/<style>.
func skipHTMLRawElement(raw []byte, pos int, tagName string) int {
	nestable := tagName == "svg" || tagName == "template" || tagName == "noscript"
	depth := 1
	n := len(raw)
	for i := pos; i < n; {
		lt := bytes.IndexByte(raw[i:], '<')
		if lt < 0 {
			return n
		}
		i += lt
		if i+2 >= n {
			return n
		}
		if raw[i+1] == '/' {
			// Candidate closing tag </tagName ...>
			j := i + 2
			for j < n && isASCIITagNameChar(raw[j]) {
				j++
			}
			if strings.EqualFold(string(raw[i+2:j]), tagName) {
				gt := bytes.IndexByte(raw[j:], '>')
				if gt < 0 {
					return n
				}
				i = j + gt + 1
				depth--
				if depth == 0 {
					return i
				}
				continue
			}
			i = j
			continue
		}
		if nestable && isASCIITagNameChar(raw[i+1]) {
			j := i + 1
			for j < n && isASCIITagNameChar(raw[j]) {
				j++
			}
			if strings.EqualFold(string(raw[i+1:j]), tagName) {
				tagEnd := findHTMLTagEnd(raw, i)
				if tagEnd < 0 {
					return n
				}
				trimmed := bytes.TrimSpace(raw[i+1 : tagEnd])
				if len(trimmed) > 0 && trimmed[len(trimmed)-1] != '/' {
					depth++
				}
				i = tagEnd + 1
				continue
			}
		}
		i++
	}
	return n
}

func isASCIITagNameChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_' || b == ':'
}

func extractHTMLMetaAuthor(attrs []byte) (nameVal, contentVal string) {
	var isAuthor bool
	var content string
	i := 0
	n := len(attrs)
	for i < n {
		for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r') {
			i++
		}
		if i >= n {
			break
		}
		kStart := i
		for i < n && attrs[i] != '=' && attrs[i] != ' ' && attrs[i] != '\t' && attrs[i] != '\n' && attrs[i] != '\r' {
			i++
		}
		key := strings.ToLower(string(attrs[kStart:i]))
		for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r') {
			i++
		}
		if i >= n || attrs[i] != '=' {
			continue
		}
		i++ // skip '='
		for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r') {
			i++
		}
		if i >= n {
			break
		}
		var val string
		if attrs[i] == '"' || attrs[i] == '\'' {
			q := attrs[i]
			i++
			vStart := i
			for i < n && attrs[i] != q {
				i++
			}
			val = html.UnescapeString(string(attrs[vStart:i]))
			if i < n {
				i++
			}
		} else {
			vStart := i
			for i < n && attrs[i] != ' ' && attrs[i] != '\t' && attrs[i] != '\n' && attrs[i] != '\r' {
				i++
			}
			val = html.UnescapeString(string(attrs[vStart:i]))
		}
		switch key {
		case "name", "property":
			vLow := strings.ToLower(strings.TrimSpace(val))
			if vLow == "author" || vLow == "article:author" || vLow == "dc.creator" {
				isAuthor = true
			}
		case "content":
			content = strings.TrimSpace(val)
		}
	}
	if isAuthor && content != "" {
		return "author", content
	}
	return "", ""
}

func isHTMLTagStart(raw []byte, pos int) bool {
	if pos+1 >= len(raw) {
		return false
	}
	c := raw[pos+1]
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
		return true
	}
	if c == '/' && pos+2 < len(raw) {
		c2 := raw[pos+2]
		return (c2 >= 'a' && c2 <= 'z') || (c2 >= 'A' && c2 <= 'Z')
	}
	return false
}

func collapseInlineSpaces(s string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	var kept []string
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			kept = append(kept, strings.Join(fields, " "))
		}
	}
	return strings.Join(kept, "\n")
}
