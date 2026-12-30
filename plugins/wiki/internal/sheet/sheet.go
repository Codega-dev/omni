// Package sheet is a list of questions with their answers, and the file it is kept in: a
// CSV that a spreadsheet opens.
package sheet

import (
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// inRow is how many sources, and how many open questions, a row of a file has at most. An
// answer has a few of each; a file can say anything.
const inRow = 100

// styleMost is how long a list's instructions in a file may be, in bytes. A longer one is
// more than an answer is ever asked with, and is left out.
const styleMost = 4 << 10

// ErrNotText is a file that is no text in UTF-8, such as a workbook.
var ErrNotText = errors.New(`it is not text in UTF-8: save it from the spreadsheet as "CSV UTF-8"`)

// Row is one question of a list with its answer.
type Row struct {
	Question     string
	Instructions string // for this row, beside the list's
	Answer       string // the model's, or what the person made of it
	// Sources are the pages the answer could rest on, one each.
	Sources []Source
	// Parts are the questions within the question, when there are several. From a file
	// only those without an answer are known, and OnlyOpen says so.
	Parts    []Part
	OnlyOpen bool
	// Asked is what the answer was asked with, nil before there was one.
	Asked *Asked
}

type Source struct {
	Title  string
	Path   string // "" for a title from a file
	Anchor string
	Cited  bool
	Out    bool // left out of the next answer
}

type Part struct {
	Question string
	Answered bool
}

type Asked struct {
	Question     string
	Instructions string
	Style        string
	Out          []string
}

// Size is how many bytes of text the row has.
func (r *Row) Size() int {
	n := len(r.Question) + len(r.Instructions) + len(r.Answer)
	for _, s := range r.Sources {
		n += len(s.Title) + len(s.Path) + len(s.Anchor)
	}
	for _, p := range r.Parts {
		n += len(p.Question)
	}
	return n
}

// Ask is what the row would be asked with now.
func (r *Row) Ask(style string) Asked {
	a := Asked{Question: strings.TrimSpace(r.Question), Instructions: strings.TrimSpace(r.Instructions), Style: style}
	for _, s := range r.Sources {
		if s.Out && s.Path != "" {
			a.Out = append(a.Out, s.Path)
		}
	}
	return a
}

// Stale reports whether the answer is to something else than what the row says now. The
// list's style is not looked at: a new one is applied to all rows at once.
func (r *Row) Stale() bool {
	if strings.TrimSpace(r.Question) == "" {
		return false
	}
	if r.Asked == nil {
		return r.Answer == ""
	}
	now := r.Ask(r.Asked.Style)
	return now.Question != r.Asked.Question || now.Instructions != r.Asked.Instructions || !slices.Equal(now.Out, r.Asked.Out)
}

// Open are the questions of the row the pages do not answer.
func (r *Row) Open() []string {
	var out []string
	for _, p := range r.Parts {
		if !p.Answered {
			out = append(out, p.Question)
		}
	}
	return out
}

// The columns of a file.
const (
	colQuestion = "Question"
	colRowHow   = "Instructions"
	colAnswer   = "Answer"
	colSources  = "Sources"
	colCited    = "Cited Sources"
	colOpen     = "Unanswered Questions"
	colStyle    = "Sheet Instructions"
)

var sheetColumns = []string{colQuestion, colRowHow, colAnswer, colSources, colCited, colOpen, colStyle}

// otherNames are the headings that other programs give the same columns.
var otherNames = map[string]string{
	"questions": colQuestion, "original input": colQuestion, "output": colAnswer, "input sources": colSources,
}

// column is the column that a heading names, "" for none of the file's.
func column(heading string) string {
	heading = strings.TrimSpace(heading)
	if i := slices.IndexFunc(sheetColumns, func(c string) bool { return strings.EqualFold(heading, c) }); i >= 0 {
		return sheetColumns[i]
	}
	return otherNames[strings.ToLower(heading)]
}

// separator is what is between the columns of data. A spreadsheet writes semicolons where
// numbers have a decimal comma. Only a heading tells: any of them can be in a question.
func separator(data []byte) rune {
	first, _, _ := strings.Cut(string(data[:min(len(data), 4096)]), "\n")
	for _, sep := range ",;\t" {
		for _, cell := range strings.Split(first, string(sep)) {
			if column(strings.Trim(strings.TrimSpace(cell), `"`)) == colQuestion {
				return sep
			}
		}
	}
	return ','
}

// Read reads the questions of a CSV file, most at most. In a file with a heading for the
// questions, the columns that Write writes are found by theirs, the first of each; in any
// other the questions are the first column.
//
// **Ensures:** a cell may hold line breaks and separators when it is quoted. Rows without a
// question are left out. What comes after most rows is not read. A row has its own copy of
// its texts, and keeps nothing else of the file.
// **On what is no text in UTF-8:** ErrNotText.
func Read(data []byte, most int) ([]Row, error) {
	data = bytes.TrimPrefix(data, []byte("\uFEFF"))
	return read(data, separator(data), most)
}

func read(data []byte, comma rune, most int) ([]Row, error) {
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, ErrNotText
	}
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma, r.FieldsPerRecord, r.LazyQuotes = comma, -1, true
	at := map[string]int{colQuestion: 0}
	var rows []Row
	for first := true; len(rows) < most; first = false {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if first {
			named := map[string]int{}
			for i, heading := range rec {
				col := column(heading)
				if _, twice := named[col]; col != "" && !twice {
					named[col] = i
				}
			}
			if _, ok := named[colQuestion]; ok {
				at = named
				continue
			}
		}
		cell := func(col string) string {
			if i, ok := at[col]; ok && i < len(rec) {
				return strings.TrimSpace(rec[i])
			}
			return ""
		}
		// A cell is a part of the text of its whole line, which lives as long as the cell.
		own := func(col string) string { return strings.Clone(cell(col)) }
		row := Row{Question: own(colQuestion), Instructions: own(colRowHow), Answer: own(colAnswer)}
		if row.Question == "" {
			continue
		}
		cited := readSources(cell(colCited))
		row.Sources = readSources(cell(colSources))
		for _, c := range cited {
			i := slices.IndexFunc(row.Sources, func(s Source) bool { return s.Path == c.Path && s.Title == c.Title })
			if i < 0 {
				if len(row.Sources) == inRow {
					break
				}
				row.Sources = append(row.Sources, c)
				i = len(row.Sources) - 1
			}
			row.Sources[i].Cited = true
		}
		for _, q := range strings.SplitN(cell(colOpen), " | ", inRow+1) {
			if q = strings.TrimSpace(q); q != "" && len(row.Parts) < inRow {
				row.Parts, row.OnlyOpen = append(row.Parts, Part{Question: strings.Clone(q)}), true
			}
		}
		if row.Answer != "" || row.OnlyOpen {
			style := ""
			if len(cell(colStyle)) <= styleMost {
				style = own(colStyle)
			}
			a := row.Ask(style)
			row.Asked = &a
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// Write is the rows as a CSV file. link is the address of a source.
func Write(rows []Row, link func(Source) string) []byte {
	var b bytes.Buffer
	b.WriteString("\uFEFF") // else Excel takes it for something other than UTF-8
	w := csv.NewWriter(&b)
	_ = w.Write(sheetColumns) // a Buffer takes everything
	for _, r := range rows {
		var in, cited []string
		for _, s := range r.Sources {
			one := strings.ReplaceAll(s.Title, ";", ",") + "||" + s.Path + "||" + strings.ReplaceAll(link(s), ";", "%3B")
			one = strings.TrimRight(one, "|")
			if s.Cited {
				cited = append(cited, one)
			}
			if !s.Out {
				in = append(in, one)
			}
		}
		style := ""
		if r.Asked != nil {
			style = r.Asked.Style
		}
		_ = w.Write([]string{asText(r.Question), asText(r.Instructions), asText(r.Answer), asText(strings.Join(in, "; ")), asText(strings.Join(cited, "; ")), asText(strings.Join(r.Open(), " | ")), asText(style)})
	}
	w.Flush()
	return b.Bytes()
}

// asText keeps a spreadsheet from running a cell as a formula: the cell starts with a
// space then, which Read drops. The wide forms of the signs count as the signs do.
func asText(s string) string {
	if first, _ := utf8.DecodeRuneInString(s); s != "" && strings.ContainsRune("=+-@＝＋－＠\t\r\n", first) {
		return " " + s
	}
	return s
}

func readSources(cell string) []Source {
	var out []Source
	for _, one := range strings.Split(cell, ";") {
		if len(out) == inRow {
			break
		}
		f := strings.SplitN(one, "||", 3)
		s := Source{Title: strings.Clone(strings.TrimSpace(f[0]))}
		if s.Title == "" {
			continue
		}
		if len(f) > 1 {
			s.Path = strings.Clone(strings.TrimLeft(strings.TrimSpace(f[1]), "/"))
		}
		if !slices.ContainsFunc(out, func(o Source) bool { return o.Path == s.Path && o.Title == s.Title }) {
			out = append(out, s)
		}
	}
	return out
}

// Pasted are the questions of a text pasted into a question's field: the first column
// of cells copied from a spreadsheet, or lines, most at most. nil when it is one question.
func Pasted(text string, most int) []string {
	if !strings.Contains(strings.TrimSpace(text), "\n") {
		return nil
	}
	rows, err := read([]byte(text), '\t', most)
	if err != nil || len(rows) < 2 {
		return nil
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Question
	}
	return out
}
