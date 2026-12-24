package kepub

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"path"
	"strings"
	"sync"

	"github.com/pgaskin/htmlstream"
	"github.com/pgaskin/htmlstream/polyglot"
	"github.com/pgaskin/kepubify/v5/internal"
)

const nsOCF = "urn:oasis:names:tc:opendocument:xmlns:container"

// Convert converts the EPUB root r into a new EPUB written to w. If r is a
// [zip.Reader], the original zip metadata and unmodified compressed data are
// preserved where possible.
//
// If the EPUB is already a KEPUB (i.e., the body of a content document contains
// an element with the koboSpan class and a kobo.N.M id), [ErrAlreadyKepub] is
// returned before anything is written to w unless [Options.ReprocessKepub] is
// set.
//
// Some files are filtered from the EPUB:
//
//   - [extra] remove calibre_bookmarks.txt
//   - [extra] remove iBooks metadata
//   - [extra] remove macOS metadata
//   - [extra] remove Windows metadata
//
// For the OPF:
//
//   - [mandatory] add the cover-image property to the cover if not already declared.
//     Kobo only supports the standardized EPUB3-style method of specifying the
//     cover (`manifest>item[properties="cover-image"]`), but most older EPUBs
//     will reference the manifest item with a meta element like
//     `meta[name="cover"][content="{manifest-item-id}"]`. or just set the
//     manifest item ID to `cover` instead of using `properties`.
//
//   - [extra] remove unnecessary Calibre metadata.
//     Removes extraneous metadata elements commonly added by Calibre.
//
//   - [important] percent-encode manifest hrefs.
//     Characters which aren't allowed in URLs (e.g., spaces) are
//     percent-encoded, and the guide references are rewritten to the
//     manifest's encoding.
//
// For the NCX and the content documents (in addition to [TransformContent]):
//
//   - [important] rewrite references to manifest items in the NCX and
//     hyperlinks in the content documents to the manifest's encoding.
//     Kobo treats differently encoded references to the same file (e.g., with
//     a space and with %20) as different files, which doubles the page count
//     and breaks navigation (#101). Case differences are fixed if exactly one
//     file matches. References in the NCX and nav document to files which
//     aren't in the manifest emit warnings to [Options.Warn].
//
// If processing untrusted EPUBs, r should be a [zip.Reader] or other
// in-memory/sandboxed filesystem, rather than an on-disk filesystem since paths
// are not sanitized.
//
// The output is deterministic and should be byte-identical for conversions
// using the same kepubify/dependency/Go versions.
func Convert(ctx context.Context, w io.Writer, r fs.FS, opt Options) error {
	type FileAction int
	const (
		FileActionCopy             = 0
		FileActionIgnore           = 1
		FileActionTransformContent = 2
		FileActionTransformOPF     = 3
		FileActionTransformNCX     = 4
	)

	p := opt.progress()

	if tmp, ok := r.(*zip.ReadCloser); ok {
		r = &tmp.Reader
	}

	p(0, true)

	var files []*zip.FileHeader
	if zr, ok := r.(*zip.Reader); ok {
		// if it's a zip, preserve the original FileHeaders
		files = make([]*zip.FileHeader, len(zr.File))
		for i, f := range zr.File {
			files[i] = &f.FileHeader
		}
	} else if err := fs.WalkDir(r, ".", func(path string, d fs.DirEntry, err error) error {
		// if it's not a zip, create fake FileHeaders
		if !d.IsDir() {
			i, err := d.Info()
			if err != nil {
				return fmt.Errorf("get info for %q: %w", path, err)
			}

			// based on zip.FileInfoHeader, but we don't set the mode
			fh := &zip.FileHeader{
				Name:               path,
				Method:             zip.Deflate,
				UncompressedSize64: uint64(i.Size()),
			}
			fh.SetModTime(i.ModTime())
			if fh.UncompressedSize64 > math.MaxUint32 {
				fh.UncompressedSize = math.MaxUint32
			} else {
				fh.UncompressedSize = uint32(fh.UncompressedSize64)
			}

			// because it's an epub (but this won't matter because we skip it)
			if path == "mimetype" {
				fh.Method = zip.Store
			}

			files = append(files, fh)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("find files: %w", err)
	}

	fileAct := make([]FileAction, len(files))
	fileIdx := make(map[string]int, len(files))

	for i, f := range files {
		fileIdx[f.Name] = i
	}

	opf, err := epubPackage(r)
	if err != nil {
		return fmt.Errorf("read source EPUB: %w", err)
	}

	cd, err := epubContentDocuments(r, opf)
	if err != nil {
		return fmt.Errorf("read source EPUB: %w", err)
	}

	if !opt.ReprocessKepub {
		if kepub, err := epubIsKepub(r, cd); err != nil {
			return fmt.Errorf("read source EPUB: %w", err)
		} else if kepub {
			return ErrAlreadyKepub
		}
	}

	opfData, err := fs.ReadFile(r, opf)
	if err != nil {
		return fmt.Errorf("read source EPUB: %w", err)
	}
	hrefs, err := newManifestHrefs(r, opf, opfData)
	if err != nil {
		return fmt.Errorf("read source EPUB: parse OPF package: %w", err)
	}
	warnHref := func(name, href string) {
		if opt.Warn != nil {
			opt.Warn(name, fmt.Sprintf("href %q doesn't refer to a manifest item", href))
		}
	}

	// mark the opf to be transformed
	fileAct[fileIdx[opf]] = FileActionTransformOPF

	// mark the content files to be transformed
	for _, fn := range cd {
		if i, ok := fileIdx[fn]; ok {
			fileAct[i] = FileActionTransformContent
		} else {
			// OCF zips are generally case-sensitive, but we'll attempt to do a
			// case-insensitive match if we can't find the file (but that we
			// won't fix the filename case mismatch).
			fn = strings.ToLower(fn)
			for i, f := range files {
				if strings.ToLower(f.Name) == fn {
					fileAct[i] = FileActionTransformContent
					break
				}
			}
			// ignore any failures
		}
	}

	// get rid of any directory entries if they made it here (most likely from a zip which has them)
	for i, f := range files {
		if f.Mode().IsDir() || f.Name[len(f.Name)-1] == '/' {
			fileAct[i] = FileActionIgnore
		}
	}

	// mark the files to be removed
	for i, f := range files {
		if transformFileFilter(f.Name) {
			fileAct[i] = FileActionIgnore
		}
	}

	// we'll manually create the mimetype file
	if i, ok := fileIdx["mimetype"]; ok {
		fileAct[i] = FileActionIgnore
	}

	// transform the NCX now, but only replace it if it was changed
	var ncx *bytes.Buffer
	if i, ok := fileIdx[hrefs.ncx]; ok && fileAct[i] == FileActionCopy {
		f := files[i]
		rc, err := r.Open(f.Name)
		if err != nil {
			return fmt.Errorf("transform %q: %w", f.Name, err)
		}
		ncx = bytes.NewBuffer(nil)
		changed, err := transformNCX(ncx, rc, f.Name, hrefs, warnHref)
		rc.Close()
		if err != nil {
			return fmt.Errorf("transform %q: %w", f.Name, err)
		}
		if changed {
			fileAct[i] = FileActionTransformNCX
		}
	}

	// initialize the output EPUB
	zw := zip.NewWriter(w)

	// the mimetype file must be first
	if err := epubWriteMimetype(zw); err != nil {
		return fmt.Errorf("write mimetype: %w", err)
	}

	var n int
	written := func() {
		n++
		p(float64(n)/float64(len(files)), false)
	}

	// we don't need to do anything with files to be removed

	// copy the unchanged files first
	for i, f := range files {
		if fileAct[i] != FileActionCopy {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if zr, ok := r.(*zip.Reader); ok {
			err = zw.Copy(zr.File[i])
		} else {
			err = zipCopyFS(zw, f, r)
		}
		if err != nil {
			return fmt.Errorf("copy %q to output EPUB: %w", f.Name, err)
		}
		written()
	}

	// transform the OPF, adding the dummy titlepage if needed
	{
		f := files[fileIdx[opf]]
		rc, err := r.Open(f.Name)
		if err != nil {
			return fmt.Errorf("transform %q: %w", f.Name, err)
		}
		buf := bytes.NewBuffer(nil)
		err = transformOPF(buf, rc, hrefs)
		rc.Close()
		if err != nil {
			return fmt.Errorf("transform %q: %w", f.Name, err)
		}
		if fn, tp, add, err := transformDummyTitlepage(r, opf, buf, opt); err != nil {
			return fmt.Errorf("transform %q: %w", f.Name, err)
		} else if add {
			fh := &zip.FileHeader{
				Name:   fn,
				Method: zip.Deflate,
			}
			fh.SetMode(0666)
			if err := zipReplace(zw, fh, tp); err != nil {
				return fmt.Errorf("write new file %q to output EPUB: %w", fn, err)
			}
		}
		if err := zipReplace(zw, f, buf); err != nil {
			return fmt.Errorf("write %q to output EPUB: %w", f.Name, err)
		}
		written()
	}

	// write the transformed NCX
	for i, f := range files {
		if fileAct[i] == FileActionTransformNCX {
			if err := zipReplace(zw, f, ncx); err != nil {
				return fmt.Errorf("write %q to output EPUB: %w", f.Name, err)
			}
			written()
		}
	}

	// transform the content documents in parallel, writing them in order
	var content []int
	for i := range files {
		if fileAct[i] == FileActionTransformContent {
			content = append(content, i)
		}
	}

	// reuse a pool of buffers
	pool := &sync.Pool{
		New: func() any {
			return bytes.NewBuffer(nil)
		},
	}
	for k, buf := range internal.Parallel(ctx, opt.workers(), content, func(_, i int) (*bytes.Buffer, error) {
		f := files[i]
		rc, err := r.Open(f.Name)
		if err != nil {
			return nil, fmt.Errorf("transform %q: %w", f.Name, err)
		}
		fixHref := func(href string) string {
			fixed, ok := hrefs.Fix(f.Name, href)
			if !ok && f.Name == hrefs.nav {
				warnHref(f.Name, href)
			}
			return fixed
		}
		buf := pool.Get().(*bytes.Buffer)
		err = transformContent(buf, rc, opt, f.Name, fixHref)
		rc.Close()
		if err != nil {
			buf.Reset()
			pool.Put(buf)
			return nil, fmt.Errorf("transform %q: %w", f.Name, err)
		}
		return buf, nil
	})(&err) {
		f := files[content[k]]
		if err := zipReplace(zw, f, buf); err != nil {
			return fmt.Errorf("write %q to output EPUB: %w", f.Name, err)
		}
		buf.Reset()
		pool.Put(buf)
		written()
	}
	if err != nil {
		return err
	}

	// finalize the output
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finalize output EPUB: %w", err)
	}

	p(1, true)
	return nil
}

// epubWriteMimetype writes the mimetype file to an EPUB. It must be called
// before any other files are written.
func epubWriteMimetype(epub *zip.Writer) error {
	w, err := epub.CreateHeader(&zip.FileHeader{
		Name:   "mimetype",
		Method: zip.Store,
	})
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "application/epub+zip")
	return err
}

// epubPackage gets the filename of the first OPF package document from the OCF
// container.
//
// OCF containers can have technically more than one package document, but like
// most reading systems, we'll just use the first one.
func epubPackage(epub fs.FS) (string, error) {
	var (
		isContainer = htmlstream.TagNS(nsOCF, "container")
		isRootfiles = htmlstream.TagNS(nsOCF, "rootfiles")
		isRootfile  = htmlstream.TagNS(nsOCF, "rootfile")
	)

	// we will be lenient about the mimetype file by not checking for it

	ocf, err := fs.ReadFile(epub, "META-INF/container.xml")
	if err != nil {
		return "", fmt.Errorf("parse OCF container: %w", err)
	}
	if ocf, err = transformOPFUTF8(ocf); err != nil {
		return "", fmt.Errorf("parse OCF container: %w", err)
	}

	var (
		root      bool // root is container
		rootfiles bool // in rootfiles under root
	)
	rd := htmlstream.NewReader(bytes.NewReader(ocf))
	rd.SetMode(htmlstream.XML)
	for tok := range rd.All() {
		if tok.Kind() == htmlstream.EndTag {
			if rd.Depth() == 1 {
				break // only read the first root element (others are malformed)
			}
			if rd.Depth() == 2 {
				rootfiles = false
			}
			continue
		}
		switch {
		case tok.Kind() != htmlstream.StartTag:
		case rd.Depth() == 1:
			if root = isContainer(tok); !root {
				return "", fmt.Errorf("parse OCF container: root element is not an OCF container element")
			}
			if v := attrValue(tok, "version"); v != "1.0" {
				return "", fmt.Errorf("parse OCF container: invalid OCF version %q", v)
			}
		case rd.Depth() == 2:
			rootfiles = tok.Opens() && isRootfiles(tok)
		case rd.Depth() == 3 && rootfiles && isRootfile(tok):
			if attrValue(tok, "media-type") == "application/oebps-package+xml" {
				return attrValue(tok, "full-path"), nil
			}
		}
	}
	if err := rd.Err(); err != nil {
		return "", fmt.Errorf("parse OCF container: %w", err)
	}
	if !root {
		return "", fmt.Errorf("parse OCF container: no root element")
	}
	return "", fmt.Errorf("parse OCF container: no valid package documents found")
}

// epubContentDocuments gets the XHTML content document filenames in the
// provided EPUB OPF package document.
//
// While application/xhtml+xml is the only officially accepted type (as of EPUB
// 2.0.1 - 3.3), some invalid EPUBs use text/html, and others use
// application/xml or text/xml with a .htm, .xhtml, or .html extension.
func epubContentDocuments(epub fs.FS, pkg string) ([]string, error) {
	opf, err := fs.ReadFile(epub, pkg)
	if err != nil {
		return nil, fmt.Errorf("parse OPF package: %w", err)
	}
	if opf, err = transformOPFUTF8(opf); err != nil {
		return nil, fmt.Errorf("parse OPF package: %w", err)
	}

	var (
		docs     []string
		root     bool // root element is a package element
		manifest bool // in a manifest child element of the root
	)
	rd := htmlstream.NewReader(bytes.NewReader(opf))
	rd.SetMode(htmlstream.XML)
	for tok := range rd.All() {
		if tok.Kind() == htmlstream.EndTag {
			if rd.Depth() == 1 {
				break // only read the first root element (others are malformed)
			}
			if rd.Depth() == 2 {
				manifest = false
			}
			continue
		}
		switch {
		case tok.Kind() != htmlstream.StartTag:
		case rd.Depth() == 1:
			if root = isPackage(tok); !root {
				return nil, fmt.Errorf("parse OPF package: root element is not an OPF package element")
			}
		case rd.Depth() == 2:
			manifest = tok.Opens() && isManifest(tok)
		case rd.Depth() == 3 && manifest && isManifestItem(tok):
			href := attrValue(tok, "href")
			switch attrValue(tok, "media-type") {
			case "application/xhtml+xml", "text/html":
				docs = append(docs, epubHref(epub, pkg, href))
				continue
			}
			switch strings.ToLower(path.Ext(href)) {
			case ".htm", ".html", ".xhtml":
				docs = append(docs, epubHref(epub, pkg, href))
				continue
			}
		}
	}
	if err := rd.Err(); err != nil {
		return nil, fmt.Errorf("parse OPF package: %w", err)
	}
	if !root {
		return nil, fmt.Errorf("parse OPF package: no root element")
	}

	return docs, nil
}

// epubHref resolves the href of a manifest item of the OPF package document pkg
// to the name of the file in epub. The href is percent-decoded unless only the
// file with the undecoded name exists.
func epubHref(epub fs.FS, pkg, href string) string {
	name := path.Join(path.Dir(pkg), href)
	if p, err := url.PathUnescape(href); err == nil && p != href {
		decoded := path.Join(path.Dir(pkg), p)
		if _, err := fs.Stat(epub, decoded); err == nil {
			return decoded
		}
		if _, err := fs.Stat(epub, name); err != nil {
			return decoded
		}
	}
	return name
}

// epubIsKepub reports whether any of the content documents cd contain a Kobo
// span (see hasKoboSpan). Content documents which can't be opened are ignored
// like in Convert.
func epubIsKepub(epub fs.FS, cd []string) (bool, error) {
	for _, fn := range cd {
		f, err := epub.Open(fn)
		if err != nil {
			continue
		}

		// cheap check first so most EPUBs don't need to be parsed
		found, err := readerContains(f, []byte("koboSpan"))
		f.Close()
		if err != nil {
			return false, fmt.Errorf("read %q: %w", fn, err)
		}
		if !found {
			continue
		}

		// the string could be in a comment, style, script, or text
		f, err = epub.Open(fn)
		if err != nil {
			continue
		}
		found, err = hasKoboSpan(f)
		f.Close()
		if err != nil {
			return false, fmt.Errorf("parse %q: %w", fn, err)
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

func hasKoboSpan(r io.Reader) (bool, error) {
	var errFound = errors.New("found") // sentinel error so we can stop reading

	var body bool
	err := convert(io.Discard, r, polyglot.Options{
		OnTag: func(e *polyglot.Tag) {
			switch {
			case e.NS == htmlstream.NamespaceXHTML && e.Local == "body":
				body = e.Start
			case body && e.Start && e.Token != nil && isKoboSpan(e.Token) && isKoboSpanID(attrValue(e.Token, "id")):
				e.Writer().Fail(errFound)
			}
		},
	})
	if errors.Is(err, errFound) {
		return true, nil
	}
	return false, err
}

func isKoboSpanID(id string) bool {
	rest, ok := strings.CutPrefix(id, "kobo.")
	if !ok {
		return false
	}
	para, seg, ok := strings.Cut(rest, ".")
	return ok && isDigits(para) && isDigits(seg)
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) != 0
}

func readerContains(r io.Reader, needle []byte) (bool, error) {
	buf := make([]byte, 32*1024)
	keep := 0 // bytes kept from the previous chunk so a match across chunks is found
	for {
		n, err := r.Read(buf[keep:])
		end := keep + n
		if bytes.Contains(buf[:end], needle) {
			return true, nil
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		keep = min(len(needle)-1, end)
		copy(buf, buf[end-keep:end])
	}
}

// zipReplace copies a file from one zip archive to another, preserving the
// metadata, replacing the content, and force-enabling compression.
func zipReplace(z *zip.Writer, f *zip.FileHeader, r io.Reader) error {
	w, err := z.CreateHeader(&zip.FileHeader{
		Name:          f.Name,
		Comment:       f.Comment,
		Method:        zip.Deflate,
		Modified:      f.Modified,
		ModifiedTime:  f.ModifiedTime,
		ModifiedDate:  f.ModifiedDate,
		Extra:         zipExtra(f),
		ExternalAttrs: f.ExternalAttrs,
	})
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	return err
}

// zipExtra returns the extra fields of f for a new header written with
// [zip.Writer.CreateHeader], leaving out malformed fields (#97), the zip64
// field, and if f.Modified is set, the extended timestamp field (which will be
// added by [zip.Writer.CreateHeader]).
func zipExtra(f *zip.FileHeader) []byte {
	const (
		zip64ExtraID   = 0x0001
		extTimeExtraID = 0x5455
	)
	var extra []byte
	for b := f.Extra; len(b) >= 4; {
		id, size := binary.LittleEndian.Uint16(b), int(binary.LittleEndian.Uint16(b[2:]))
		if 4+size > len(b) {
			break
		}
		if id != zip64ExtraID && (id != extTimeExtraID || f.Modified.IsZero()) {
			extra = append(extra, b[:4+size]...)
		}
		b = b[4+size:]
	}
	return extra
}

// zipCopy copies a file from a FS to a zip using the information in the
// provided FileHeader.
func zipCopyFS(z *zip.Writer, f *zip.FileHeader, fs fs.FS) error {
	rc, err := fs.Open(f.Name)
	if err != nil {
		return err
	}
	defer rc.Close()

	w, err := z.CreateHeader(&zip.FileHeader{
		Name:          f.Name,
		Comment:       f.Comment,
		Method:        f.Method,
		Modified:      f.Modified,
		ModifiedTime:  f.ModifiedTime,
		ModifiedDate:  f.ModifiedDate,
		Extra:         zipExtra(f),
		ExternalAttrs: f.ExternalAttrs,
	})
	if err != nil {
		return err
	}

	_, err = io.Copy(w, rc)
	return err
}

// transformFileFilter returns true if a file should be filtered from the EPUB.
func transformFileFilter(fn string) bool {
	switch path.Base(fn) {
	case "calibre_bookmarks.txt": // Calibre
		return true
	case "iTunesMetadata.plist", "iTunesArtwork.plist": // iBooks
		return true
	case ".DS_Store", ".DS_STORE": // macOS
		return true
	case "thumbs.db", "Thumbs.db": // Windows
		return true
	}
	return strings.HasPrefix(fn, "__MACOSX/") // macOS archivers
}
