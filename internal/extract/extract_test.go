package extract

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func pack(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	for name, body := range parts {
		w, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const relationsHead = `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`

func TestOfficeText(t *testing.T) {
	for _, tt := range []struct {
		name  string
		parts map[string]string
		want  string
	}{
		{"plan.docx", map[string]string{
			"word/document.xml": `<w:document xmlns:w="w" xmlns:mc="mc"><w:body>
				<w:p><w:pPr><w:pStyle w:val="Heading1"/><w:tabs><w:tab w:val="left" w:pos="720"/></w:tabs></w:pPr><w:r><w:t>Plan</w:t><w:tab/><w:t>1</w:t></w:r></w:p>
				<w:p><w:r><w:t xml:space="preserve">Ship </w:t></w:r><w:r><w:t>it &amp; rest</w:t></w:r><w:del><w:r><w:delText>gone</w:delText></w:r></w:del></w:p>
				<w:tbl><w:tr><w:tc><w:p><w:r><w:t>a</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>b</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
				<mc:AlternateContent><mc:Choice><w:p><w:r><w:t>box</w:t></w:r></w:p></mc:Choice><mc:Fallback><w:p><w:r><w:t>box again</w:t></w:r></w:p></mc:Fallback></mc:AlternateContent>
			</w:body></w:document>`,
		}, "# Plan\t1\nShip it & rest\na \tb \t\nbox"},
		// The second slide in the deck is the first file.
		{"deck.pptx", map[string]string{
			"ppt/presentation.xml":            `<p:presentation xmlns:p="p" xmlns:r="r"><p:sldIdLst><p:sldId id="256" r:id="rId2"/><p:sldId id="257" r:id="rId1"/></p:sldIdLst></p:presentation>`,
			"ppt/_rels/presentation.xml.rels": relationsHead + `<Relationship Id="rId1" Target="slides/slide1.xml"/><Relationship Id="rId2" Target="/ppt/slides/slide2.xml"/></Relationships>`,
			"ppt/slides/slide1.xml":           `<p:sld xmlns:p="p" xmlns:a="a"><a:p><a:r><a:t>Costs</a:t></a:r></a:p></p:sld>`,
			"ppt/slides/slide2.xml":           `<p:sld xmlns:p="p" xmlns:a="a"><a:p><a:r><a:t>Welcome</a:t></a:r></a:p></p:sld>`,
		}, "## Slide 1\nWelcome\n\n## Slide 2\nCosts"},
		{"sales.xlsx", map[string]string{
			"xl/workbook.xml":            `<workbook xmlns:r="r"><sheets><sheet name="Q1" sheetId="1" r:id="rId1"/></sheets></workbook>`,
			"xl/_rels/workbook.xml.rels": relationsHead + `<Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`,
			"xl/sharedStrings.xml":       `<sst><si><t>Region</t></si><si><r><t>No</t></r><r><t>rth</t></r><rPh><t>x</t></rPh></si></sst>`,
			"xl/styles.xml":              `<styleSheet><numFmts><numFmt numFmtId="164" formatCode="[Red]0.0&quot;d&quot;"/></numFmts><cellStyleXfs><xf numFmtId="14"/></cellStyleXfs><cellXfs><xf numFmtId="0"/><xf numFmtId="14"/><xf numFmtId="164"/><xf numFmtId="22"/></cellXfs></styleSheet>`,
			"xl/worksheets/sheet1.xml": `<worksheet><sheetData>
				<row r="1"><c r="A1" t="s"><v>0</v></c><c r="C1" t="inlineStr"><is><t>Date</t></is></c></row>
				<row r="2"/>
				<row r="3"><c r="A3" t="s"><v>1</v></c><c r="B3" s="2"><v>12.5</v></c><c r="C3" s="1"><v>45658</v></c><c r="D3" s="3"><v>45658.5</v></c><c r="E3" t="b"><v>1</v></c></row>
			</sheetData></worksheet>`,
		}, "## Sheet: Q1\nRegion\t\tDate\nNorth\t12.5\t2025-01-01\t2025-01-01 12:00:00\tTRUE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Text(context.Background(), tt.name, pack(t, tt.parts))
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestDocumentsAreBounded(t *testing.T) {
	bomb := pack(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="w"><w:p>` + strings.Repeat(" ", maxUnpacked+1) + `</w:p></w:document>`,
	})
	if _, err := Text(context.Background(), "bomb.docx", bomb); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a document that unpacks past the limit returned %v", err)
	}
	long := pack(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="w"><w:p><w:t>` + strings.Repeat("a", maxText+1) + `</w:t></w:p></w:document>`,
	})
	if _, err := Text(context.Background(), "long.docx", long); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a document with too much text returned %v", err)
	}
	for name, data := range map[string][]byte{
		"text.docx":    []byte("not a zip"),
		"empty.xlsx":   pack(t, nil),
		"cut.docx":     pack(t, map[string]string{"word/document.xml": "<w:document><w:p>"}),
		"missing.pptx": pack(t, map[string]string{"ppt/presentation.xml": "<p/>"}),
	} {
		if _, err := Text(context.Background(), name, data); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s returned %v, want ErrUnreadable", name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Text(ctx, "long.docx", long); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled read returned %v", err)
	}
}

func TestPDFText(t *testing.T) {
	if _, err := exec.LookPath("pdftotext"); err != nil {
		if _, err := Text(context.Background(), "a.pdf", []byte("%PDF-1.4")); !errors.Is(err, ErrUnavailable) {
			t.Errorf("without pdftotext a PDF returned %v, want ErrUnavailable", err)
		}
		t.Skip("pdftotext is not installed")
	}
	stream := "BT /F1 24 Tf 72 700 Td (Quarterly plan) Tj ET"
	pdf := "%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n" +
		"2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n" +
		"3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>endobj\n" +
		"4 0 obj<</Length 46>>stream\n" + stream + "\nendstream endobj\n" +
		"5 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj\ntrailer<</Root 1 0 R>>\n"
	got, err := Text(context.Background(), "plan.pdf", []byte(pdf))
	if err != nil {
		t.Fatal(err)
	}
	if want := "[Page 1]\nQuarterly plan"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if _, err := Text(context.Background(), "bad.pdf", []byte("not a pdf")); !errors.Is(err, ErrUnreadable) {
		t.Errorf("a damaged PDF returned %v, want ErrUnreadable", err)
	}
}
