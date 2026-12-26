package search

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// InvalidFilterError indicates a caller-supplied search filter is malformed,
// unknown, or contradicts another filter. HTTP handlers map it to 400 Bad Request.
type InvalidFilterError struct {
	Msg string
}

func (e *InvalidFilterError) Error() string { return e.Msg }

// VolumeInfo describes one scripture volume and its canonical book list.
type VolumeInfo struct {
	Slug  string     `json:"slug"`
	Name  string     `json:"name"`
	Books []BookInfo `json:"books"`
}

// BookInfo describes one scripture book.
type BookInfo struct {
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	Verses int    `json:"verses,omitempty"`
}

// CollectionInfo describes one manual, book, or study-aid collection.
type CollectionInfo struct {
	Slug    string `json:"slug"`
	Name    string `json:"name,omitempty"`
	Entries int    `json:"entries"`
}

// FilterCatalog is the complete set of valid filter values for /api/filters
// and gospel_list(type="filters").
type FilterCatalog struct {
	Modes      []string `json:"modes"`
	Sources    []string `json:"sources"`
	Scriptures struct {
		Volumes []VolumeInfo `json:"volumes"`
	} `json:"scriptures"`
	Talks struct {
		MinYear int `json:"min_year"`
		MaxYear int `json:"max_year"`
	} `json:"talks"`
	Collections struct {
		Manuals   []CollectionInfo `json:"manuals"`
		Books     []CollectionInfo `json:"books"`
		StudyAids []CollectionInfo `json:"study_aids"`
	} `json:"collections"`
}

type volumeDef struct {
	slug  string
	name  string
	books []bookDef
}

type bookDef struct {
	slug string
	name string
}

// canonicalVolumes defines the five standard works and their books in
// canonical order.
var canonicalVolumes = []volumeDef{
	{
		slug: "ot", name: "Old Testament",
		books: []bookDef{
			{"gen", "Genesis"}, {"ex", "Exodus"}, {"lev", "Leviticus"}, {"num", "Numbers"},
			{"deut", "Deuteronomy"}, {"josh", "Joshua"}, {"judg", "Judges"}, {"ruth", "Ruth"},
			{"1-sam", "1 Samuel"}, {"2-sam", "2 Samuel"}, {"1-kgs", "1 Kings"}, {"2-kgs", "2 Kings"},
			{"1-chr", "1 Chronicles"}, {"2-chr", "2 Chronicles"}, {"ezra", "Ezra"}, {"neh", "Nehemiah"},
			{"esth", "Esther"}, {"job", "Job"}, {"ps", "Psalms"}, {"prov", "Proverbs"},
			{"eccl", "Ecclesiastes"}, {"song", "Song of Solomon"}, {"isa", "Isaiah"}, {"jer", "Jeremiah"},
			{"lam", "Lamentations"}, {"ezek", "Ezekiel"}, {"dan", "Daniel"}, {"hosea", "Hosea"},
			{"joel", "Joel"}, {"amos", "Amos"}, {"obad", "Obadiah"}, {"jonah", "Jonah"},
			{"micah", "Micah"}, {"nahum", "Nahum"}, {"hab", "Habakkuk"}, {"zeph", "Zephaniah"},
			{"hag", "Haggai"}, {"zech", "Zechariah"}, {"mal", "Malachi"},
		},
	},
	{
		slug: "nt", name: "New Testament",
		books: []bookDef{
			{"matt", "Matthew"}, {"mark", "Mark"}, {"luke", "Luke"}, {"john", "John"},
			{"acts", "Acts"}, {"rom", "Romans"}, {"1-cor", "1 Corinthians"}, {"2-cor", "2 Corinthians"},
			{"gal", "Galatians"}, {"eph", "Ephesians"}, {"philip", "Philippians"}, {"col", "Colossians"},
			{"1-thes", "1 Thessalonians"}, {"2-thes", "2 Thessalonians"}, {"1-tim", "1 Timothy"}, {"2-tim", "2 Timothy"},
			{"titus", "Titus"}, {"philem", "Philemon"}, {"heb", "Hebrews"}, {"james", "James"},
			{"1-pet", "1 Peter"}, {"2-pet", "2 Peter"}, {"1-jn", "1 John"}, {"2-jn", "2 John"},
			{"3-jn", "3 John"}, {"jude", "Jude"}, {"rev", "Revelation"},
		},
	},
	{
		slug: "bofm", name: "Book of Mormon",
		books: []bookDef{
			{"1-ne", "1 Nephi"}, {"2-ne", "2 Nephi"}, {"jacob", "Jacob"}, {"enos", "Enos"},
			{"jarom", "Jarom"}, {"omni", "Omni"}, {"w-of-m", "Words of Mormon"},
			{"mosiah", "Mosiah"}, {"alma", "Alma"}, {"hel", "Helaman"},
			{"3-ne", "3 Nephi"}, {"4-ne", "4 Nephi"}, {"morm", "Mormon"},
			{"ether", "Ether"}, {"moro", "Moroni"},
		},
	},
	{
		slug: "dc-testament", name: "Doctrine and Covenants",
		books: []bookDef{
			{"dc", "D&C"}, {"od", "Official Declaration"},
		},
	},
	{
		slug: "pgp", name: "Pearl of Great Price",
		books: []bookDef{
			{"moses", "Moses"}, {"abr", "Abraham"}, {"js-m", "JS—Matthew"},
			{"js-h", "Joseph Smith—History"}, {"a-of-f", "Articles of Faith"},
		},
	},
}

var (
	volumeBySlug   = map[string]volumeDef{}
	bookToVolume   = map[string]string{}
	bookDisplayMap = map[string]string{}
)

func init() {
	for _, v := range canonicalVolumes {
		volumeBySlug[v.slug] = v
		for _, b := range v.books {
			bookToVolume[b.slug] = v.slug
			bookDisplayMap[b.slug] = b.name
		}
	}
}

var volumeAliases = map[string]string{
	"ot":                     "ot",
	"old testament":          "ot",
	"nt":                     "nt",
	"new testament":          "nt",
	"bofm":                   "bofm",
	"bom":                    "bofm",
	"book of mormon":         "bofm",
	"dc testament":           "dc-testament",
	"dc":                     "dc-testament",
	"d c":                    "dc-testament",
	"d and c":                "dc-testament",
	"d&c":                    "dc-testament",
	"doctrine and covenants": "dc-testament",
	"doctrine & covenants":   "dc-testament",
	"doctrine covenants":     "dc-testament",
	"pgp":                    "pgp",
	"pogp":                   "pgp",
	"pearl of great price":   "pgp",
}

var studyAidNames = map[string]string{
	"bd":  "Bible Dictionary",
	"gs":  "Guide to the Scriptures",
	"jst": "Joseph Smith Translation",
	"tg":  "Topical Guide",
}

var studyAidAliases = map[string]string{
	"bd":                       "bd",
	"bible dictionary":         "bd",
	"gs":                       "gs",
	"guide to the scriptures":  "gs",
	"jst":                      "jst",
	"joseph smith translation": "jst",
	"tg":                       "tg",
	"topical guide":            "tg",
}

var namePunct = strings.NewReplacer("—", " ", "–", " ", "-", " ", ".", "", ",", "")

// NormalizeVolume maps a volume name or slug ("Old Testament", "ot", "Book of
// Mormon", "bofm", "D&C", "dc-testament", "pgp") to its canonical DB slug.
func NormalizeVolume(input string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(input))
	if s == "" {
		return "", false
	}
	if slug, ok := volumeAliases[s]; ok {
		return slug, true
	}
	cleaned := strings.Join(strings.Fields(namePunct.Replace(s)), " ")
	if slug, ok := volumeAliases[cleaned]; ok {
		return slug, true
	}
	return "", false
}

// VolumeDisplayName returns the human-readable name for a canonical volume slug.
func VolumeDisplayName(slug string) string {
	if v, ok := volumeBySlug[slug]; ok {
		return v.name
	}
	return slug
}

// BookVolume returns the canonical volume slug for a canonical book slug.
func BookVolume(bookSlug string) string {
	return bookToVolume[bookSlug]
}

// BookDisplayName returns the human-readable name for a canonical book slug.
func BookDisplayName(bookSlug string) string {
	if name, ok := bookDisplayMap[bookSlug]; ok {
		return name
	}
	return bookSlug
}

// ValidVolumesText formats the list of valid scripture volumes for error messages.
func ValidVolumesText() string {
	parts := make([]string, 0, len(canonicalVolumes))
	for _, v := range canonicalVolumes {
		parts = append(parts, fmt.Sprintf("%s (%s)", v.name, v.slug))
	}
	return strings.Join(parts, ", ")
}

// ValidBooksText formats the list of valid scripture books (for one volume if
// volumeSlug != "", or all five volumes otherwise) for error messages.
func ValidBooksText(volumeSlug string) string {
	if volumeSlug != "" {
		if v, ok := volumeBySlug[volumeSlug]; ok {
			names := make([]string, 0, len(v.books))
			for _, b := range v.books {
				names = append(names, b.name)
			}
			return strings.Join(names, ", ")
		}
	}
	groups := make([]string, 0, len(canonicalVolumes))
	for _, v := range canonicalVolumes {
		names := make([]string, 0, len(v.books))
		for _, b := range v.books {
			names = append(names, b.name)
		}
		groups = append(groups, fmt.Sprintf("%s: %s", v.name, strings.Join(names, ", ")))
	}
	return strings.Join(groups, "; ")
}

// NormalizeStudyAid maps a study aid slug or display name ("tg", "Topical Guide")
// to its canonical aid_type slug.
func NormalizeStudyAid(input string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(input))
	if s == "" {
		return "", false
	}
	cleaned := strings.Join(strings.Fields(namePunct.Replace(s)), " ")
	if slug, ok := studyAidAliases[cleaned]; ok {
		return slug, true
	}
	return "", false
}

// StudyAidDisplayName returns the human-readable name for a study_aids.aid_type.
func StudyAidDisplayName(slug string) string {
	if name, ok := studyAidNames[slug]; ok {
		return name
	}
	return slug
}

// NormalizeBook maps a book name or abbreviation as typed or dictated to the
// canonical slug stored in scriptures.book ("1-ne", "matt", "alma", "dc").
// Returns ("", false) for anything unknown so callers fail closed.
func NormalizeBook(name string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", false
	}
	name = namePunct.Replace(name)
	name = strings.Join(strings.Fields(name), " ")
	name = leadingOrdinal(name)
	if abbr, ok := bookNameMap[name]; ok {
		return abbr, true
	}
	if abbr, ok := bookShortForms[name]; ok {
		return abbr, true
	}
	slug := strings.ReplaceAll(name, " ", "-")
	if _, ok := bookToVolume[slug]; ok {
		return slug, true
	}
	return "", false
}

func leadingOrdinal(name string) string {
	word, rest, found := strings.Cut(name, " ")
	if !found {
		if len(word) > 1 && word[0] >= '1' && word[0] <= '4' && word[1] >= 'a' && word[1] <= 'z' {
			return word[:1] + " " + word[1:]
		}
		return name
	}
	if n, ok := ordinalWords[word]; ok {
		return n + " " + rest
	}
	return name
}

var ordinalWords = map[string]string{
	"first": "1", "second": "2", "third": "3", "fourth": "4",
	"1st": "1", "2nd": "2", "3rd": "3", "4th": "4",
	"i": "1", "ii": "2", "iii": "3", "iv": "4",
}

var bookShortForms = map[string]string{
	// Old Testament
	"gn": "gen", "ge": "gen", "exo": "ex", "exod": "ex", "lv": "lev", "nu": "num", "nm": "num",
	"dt": "deut", "jos": "josh", "jdg": "judg", "jgs": "judg", "ru": "ruth",
	"1 sa": "1-sam", "2 sa": "2-sam", "1 sm": "1-sam", "2 sm": "2-sam",
	"1 ki": "1-kgs", "2 ki": "2-kgs", "1 kings": "1-kgs", "2 kings": "2-kgs",
	"1 ch": "1-chr", "2 ch": "2-chr", "1 chron": "1-chr", "2 chron": "2-chr",
	"ezr": "ezra", "est": "esth", "psa": "ps", "pss": "ps", "pro": "prov", "pr": "prov",
	"ecc": "eccl", "eccles": "eccl", "qoheleth": "eccl",
	"song of songs": "song", "canticles": "song", "sos": "song",
	"is": "isa", "je": "jer", "la": "lam", "ezk": "ezek", "eze": "ezek", "dn": "dan",
	"hos": "hosea", "ob": "obad", "jon": "jonah", "mic": "micah", "nah": "nahum",
	"zep": "zeph", "zec": "zech",
	// New Testament
	"mt": "matt", "mk": "mark", "lk": "luke", "jn": "john", "ac": "acts", "ro": "rom", "rm": "rom",
	"1 co": "1-cor", "2 co": "2-cor", "ga": "gal", "ep": "eph", "phil": "philip", "php": "philip",
	"cl": "col", "1 th": "1-thes", "2 th": "2-thes", "1 thess": "1-thes", "2 thess": "2-thes",
	"1 ti": "1-tim", "2 ti": "2-tim", "tit": "titus", "phm": "philem", "hb": "heb", "jas": "james",
	"1 pe": "1-pet", "2 pe": "2-pet", "1 pt": "1-pet", "2 pt": "2-pet",
	"1 jo": "1-jn", "2 jo": "2-jn", "3 jo": "3-jn", "1 john": "1-jn", "2 john": "2-jn", "3 john": "3-jn",
	"re": "rev", "rv": "rev", "apoc": "rev", "apocalypse": "rev",
	// Book of Mormon
	"1 nep": "1-ne", "2 nep": "2-ne", "3 nep": "3-ne", "4 nep": "4-ne",
	"jac": "jacob", "wom": "w-of-m", "mos": "mosiah", "mosi": "mosiah", "al": "alma",
	"hela": "hel", "eth": "ether", "mrm": "morm", "mro": "moro",
	// Doctrine and Covenants, Pearl of Great Price
	"d and c": "dc", "d c": "dc", "d&c": "dc", "doctrine & covenants": "dc", "doctrine and covenants": "dc",
	"official declaration": "od", "official declarations": "od",
	"abra": "abr", "jsm": "js-m", "js matt": "js-m", "js matthew": "js-m",
	"jsh": "js-h", "js hist": "js-h", "js history": "js-h",
	"aof": "a-of-f", "a of f": "a-of-f", "articles": "a-of-f",
}

var bookNameMap = map[string]string{
	// Old Testament
	"genesis": "gen", "exodus": "ex", "leviticus": "lev", "numbers": "num",
	"deuteronomy": "deut", "joshua": "josh", "judges": "judg", "ruth": "ruth",
	"1 samuel": "1-sam", "2 samuel": "2-sam", "1 kings": "1-kgs", "2 kings": "2-kgs",
	"1 chronicles": "1-chr", "2 chronicles": "2-chr", "ezra": "ezra", "nehemiah": "neh",
	"esther": "esth", "job": "job", "psalms": "ps", "psalm": "ps", "proverbs": "prov",
	"ecclesiastes": "eccl", "song of solomon": "song", "isaiah": "isa", "jeremiah": "jer",
	"lamentations": "lam", "ezekiel": "ezek", "daniel": "dan", "hosea": "hosea",
	"joel": "joel", "amos": "amos", "obadiah": "obad", "jonah": "jonah", "micah": "micah",
	"nahum": "nahum", "habakkuk": "hab", "zephaniah": "zeph", "haggai": "hag",
	"zechariah": "zech", "malachi": "mal",
	// New Testament
	"matthew": "matt", "mark": "mark", "luke": "luke", "john": "john", "acts": "acts",
	"romans": "rom", "1 corinthians": "1-cor", "2 corinthians": "2-cor",
	"galatians": "gal", "ephesians": "eph", "philippians": "philip",
	"colossians": "col", "1 thessalonians": "1-thes", "2 thessalonians": "2-thes",
	"1 timothy": "1-tim", "2 timothy": "2-tim", "titus": "titus", "philemon": "philem",
	"hebrews": "heb", "james": "james", "1 peter": "1-pet", "2 peter": "2-pet",
	"1 john": "1-jn", "2 john": "2-jn", "3 john": "3-jn", "jude": "jude",
	"revelation": "rev", "revelations": "rev",
	// Book of Mormon
	"1 nephi": "1-ne", "2 nephi": "2-ne", "jacob": "jacob", "enos": "enos",
	"jarom": "jarom", "omni": "omni", "words of mormon": "w-of-m",
	"mosiah": "mosiah", "alma": "alma", "helaman": "hel",
	"3 nephi": "3-ne", "4 nephi": "4-ne", "mormon": "morm",
	"ether": "ether", "moroni": "moro",
	// D&C
	"dc": "dc", "od": "od",
	// Pearl of Great Price
	"moses": "moses", "abraham": "abr", "js matthew": "js-m", "js history": "js-h",
	"joseph smith matthew": "js-m", "joseph smith history": "js-h",
	"articles of faith": "a-of-f",
}

// resolvedOptions holds normalized, validated search parameters ready for SQL.
type resolvedOptions struct {
	Query      string
	Mode       Mode
	Sources    []Source
	Limit      int
	Speaker    string
	Volume     string // canonical scriptures.volume slug
	Book       string // canonical scriptures.book slug
	FromYear   int
	ToYear     int
	ManualColl string // canonical manuals.collection_id (when matched)
	BookColl   string // canonical books.collection (when matched)
	AidType    string // canonical study_aids.aid_type (when matched)

	hasSubFilter bool
}

func isValidSource(src Source) bool {
	for _, s := range allSources {
		if src == s {
			return true
		}
	}
	return false
}

// resolveOptions validates and normalizes caller-supplied Options, turning
// unknown filter names or conflicting source/filter combinations into
// *InvalidFilterError (400 Bad Request). When no sub-source filter is set it
// performs zero DB queries so unfiltered searches keep today's exact path.
func (s *Searcher) resolveOptions(ctx context.Context, opt Options) (resolvedOptions, error) {
	r := resolvedOptions{
		Query:    opt.Query,
		Mode:     opt.Mode,
		Limit:    opt.Limit,
		Speaker:  strings.TrimSpace(opt.Speaker),
		FromYear: opt.FromYear,
		ToYear:   opt.ToYear,
	}
	if r.Limit <= 0 || r.Limit > 100 {
		r.Limit = 20
	}
	if r.Mode == "" {
		r.Mode = ModeHybrid
	}
	switch r.Mode {
	case ModeKeyword, ModeSemantic, ModeHybrid:
	default:
		return resolvedOptions{}, &InvalidFilterError{
			Msg: fmt.Sprintf("unknown mode %q; valid modes: keyword, semantic, hybrid", r.Mode),
		}
	}

	// Validate explicit sources if given.
	// Back-compat with existing callers: if at least one known source is named,
	// ignore unknown source words (e.g. sources=talks,study-aids still searches
	// talks). Only reject when every named source is unknown.
	var explicitSources []Source
	var unknownSources []string
	seenSrc := map[Source]bool{}
	for _, src := range opt.Sources {
		if !isValidSource(src) {
			unknownSources = append(unknownSources, string(src))
			continue
		}
		if !seenSrc[src] {
			seenSrc[src] = true
			explicitSources = append(explicitSources, src)
		}
	}
	if len(opt.Sources) > 0 && len(explicitSources) == 0 {
		return resolvedOptions{}, &InvalidFilterError{
			Msg: fmt.Sprintf("unknown source %q; valid sources: scriptures, talks, manuals, books, study_aids", strings.Join(unknownSources, ", ")),
		}
	}

	rawVol := strings.TrimSpace(opt.Volume)
	rawBook := strings.TrimSpace(opt.Book)
	rawColl := strings.TrimSpace(opt.Collection)

	if r.FromYear < 0 || r.FromYear > 9999 {
		return resolvedOptions{}, &InvalidFilterError{Msg: fmt.Sprintf("invalid from_year %d: must be a year between 1 and 9999", r.FromYear)}
	}
	if r.ToYear < 0 || r.ToYear > 9999 {
		return resolvedOptions{}, &InvalidFilterError{Msg: fmt.Sprintf("invalid to_year %d: must be a year between 1 and 9999", r.ToYear)}
	}
	if r.FromYear > 0 && r.ToYear > 0 && r.FromYear > r.ToYear {
		return resolvedOptions{}, &InvalidFilterError{
			Msg: fmt.Sprintf("from_year (%d) must be less than or equal to to_year (%d)", r.FromYear, r.ToYear),
		}
	}

	if rawVol != "" {
		slug, ok := NormalizeVolume(rawVol)
		if !ok {
			return resolvedOptions{}, &InvalidFilterError{
				Msg: fmt.Sprintf("unknown volume %q; valid volumes: %s", rawVol, ValidVolumesText()),
			}
		}
		r.Volume = slug
	}
	if rawBook != "" {
		slug, ok := NormalizeBook(rawBook)
		if !ok {
			avail, err := s.availableBooksText(ctx, r.Volume)
			if err != nil {
				return resolvedOptions{}, err
			}
			return resolvedOptions{}, &InvalidFilterError{
				Msg: fmt.Sprintf("unknown book %q; valid books: %s", rawBook, avail),
			}
		}
		r.Book = slug
	}
	if r.Volume != "" && r.Book != "" {
		if bv := BookVolume(r.Book); bv != "" && bv != r.Volume {
			avail, err := s.availableBooksText(ctx, r.Volume)
			if err != nil {
				return resolvedOptions{}, err
			}
			return resolvedOptions{}, &InvalidFilterError{
				Msg: fmt.Sprintf("book %q belongs to %s (%s), not %s (%s); books in %s: %s",
					BookDisplayName(r.Book), VolumeDisplayName(bv), bv,
					VolumeDisplayName(r.Volume), r.Volume,
					VolumeDisplayName(r.Volume), avail),
			}
		}
	}
	if r.Book != "" {
		exists, err := s.bookExistsInDB(ctx, r.Volume, r.Book)
		if err != nil {
			return resolvedOptions{}, err
		}
		if !exists {
			avail, err := s.availableBooksText(ctx, r.Volume)
			if err != nil {
				return resolvedOptions{}, err
			}
			return resolvedOptions{}, &InvalidFilterError{
				Msg: fmt.Sprintf("book %q is not in this library; available books: %s", BookDisplayName(r.Book), avail),
			}
		}
	}

	hasScripture := r.Volume != "" || r.Book != ""
	hasTalkYear := r.FromYear > 0 || r.ToYear > 0
	hasTalk := r.Speaker != "" || hasTalkYear
	hasColl := rawColl != ""

	kinds := 0
	if hasScripture {
		kinds++
	}
	if hasTalk {
		kinds++
	}
	if hasColl {
		kinds++
	}
	if kinds > 1 {
		return resolvedOptions{}, &InvalidFilterError{
			Msg: "conflicting filters: volume/book (scriptures), speaker/from_year/to_year (talks), and collection (manuals/books/study_aids) apply to different content types",
		}
	}

	// Fast path: no sub-source filter at all -> exact same behavior as before.
	if kinds == 0 {
		if len(explicitSources) == 0 {
			r.Sources = allSources
		} else {
			r.Sources = explicitSources
		}
		return r, nil
	}

	r.hasSubFilter = true

	if hasScripture {
		if len(explicitSources) > 0 && !seenSrc[SourceScriptures] {
			return resolvedOptions{}, &InvalidFilterError{
				Msg: "volume/book filters apply only to scriptures",
			}
		}
		r.Sources = []Source{SourceScriptures}
		return r, nil
	}

	if hasTalk {
		// speaker alone is a pre-existing parameter whose established behavior
		// overrides sources to talks even when sources lacked talks. New year
		// filters fail closed when sources explicitly excludes talks.
		if hasTalkYear && len(explicitSources) > 0 && !seenSrc[SourceTalks] {
			return resolvedOptions{}, &InvalidFilterError{
				Msg: "from_year and to_year filters apply only to talks",
			}
		}
		r.Sources = []Source{SourceTalks}
		return r, nil
	}

	// Collection filter: manuals, books, and/or study_aids.
	eligible := []Source{SourceManuals, SourceBooks, SourceStudyAids}
	if len(explicitSources) > 0 {
		var inter []Source
		for _, cand := range eligible {
			if seenSrc[cand] {
				inter = append(inter, cand)
			}
		}
		if len(inter) == 0 {
			return resolvedOptions{}, &InvalidFilterError{
				Msg: "collection filter applies only to manuals, books, and study_aids",
			}
		}
		eligible = inter
	}

	if err := s.resolveCollection(ctx, rawColl, eligible, &r); err != nil {
		return resolvedOptions{}, err
	}
	return r, nil
}

// bookExistsInDB reports whether the given book slug has at least one row in
// scriptures (scoped to volumeSlug when non-empty).
func (s *Searcher) bookExistsInDB(ctx context.Context, volumeSlug, bookSlug string) (bool, error) {
	var exists bool
	err := s.DB.Pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM scriptures
			WHERE book = $1 AND ($2 = '' OR volume = $2)
		)
	`, bookSlug, volumeSlug).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check book in library: %w", err)
	}
	return exists, nil
}

// availableBooksText lists the books actually present in the database (ordered
// canonically), falling back to the static canonical list only if scriptures is
// empty.
func (s *Searcher) availableBooksText(ctx context.Context, volumeSlug string) (string, error) {
	rows, err := s.DB.Pool.Query(ctx, `
		SELECT DISTINCT volume, book FROM scriptures
		WHERE ($1 = '' OR volume = $1)
	`, volumeSlug)
	if err != nil {
		return "", fmt.Errorf("list books: %w", err)
	}
	present := map[string]map[string]bool{}
	for rows.Next() {
		var v, b string
		if err := rows.Scan(&v, &b); err != nil {
			rows.Close()
			return "", fmt.Errorf("scan books: %w", err)
		}
		if present[v] == nil {
			present[v] = map[string]bool{}
		}
		present[v][b] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("list books: %w", err)
	}
	if len(present) == 0 {
		return ValidBooksText(volumeSlug), nil
	}
	if volumeSlug != "" {
		if vdef, ok := volumeBySlug[volumeSlug]; ok {
			var names []string
			for _, bdef := range vdef.books {
				if present[volumeSlug][bdef.slug] {
					names = append(names, bdef.name)
				}
			}
			if len(names) > 0 {
				return strings.Join(names, ", "), nil
			}
		}
	}
	var groups []string
	for _, vdef := range canonicalVolumes {
		bmap := present[vdef.slug]
		if len(bmap) == 0 {
			continue
		}
		var names []string
		for _, bdef := range vdef.books {
			if bmap[bdef.slug] {
				names = append(names, bdef.name)
			}
		}
		if len(names) > 0 {
			groups = append(groups, fmt.Sprintf("%s: %s", vdef.name, strings.Join(names, ", ")))
		}
	}
	if len(groups) == 0 {
		return ValidBooksText(volumeSlug), nil
	}
	return strings.Join(groups, "; "), nil
}

// closestNames picks up to maxN names closest to query (substring / token /
// common-prefix overlap), falling back to alphabetical order.
func closestNames(query string, names []string, maxN int) []string {
	if len(names) <= maxN {
		return names
	}
	ql := strings.ToLower(strings.TrimSpace(query))
	qTokens := strings.Fields(namePunct.Replace(ql))
	type scored struct {
		name  string
		score int
	}
	items := make([]scored, 0, len(names))
	for _, n := range names {
		nl := strings.ToLower(n)
		sc := 0
		if ql != "" {
			if strings.Contains(nl, ql) || strings.Contains(ql, nl) {
				sc += 100
			}
			for _, tok := range qTokens {
				if len(tok) >= 2 && strings.Contains(nl, tok) {
					sc += 20
				}
			}
			for i := 0; i < len(ql) && i < len(nl) && ql[i] == nl[i]; i++ {
				sc += 2
			}
		}
		items = append(items, scored{name: n, score: sc})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].name < items[j].name
	})
	out := make([]string, maxN)
	for i := 0; i < maxN; i++ {
		out[i] = items[i].name
	}
	return out
}

// resolveCollection validates rawColl against the live distinct collections of
// the eligible source tables (manuals, books, study_aids). On an unknown name
// it returns *InvalidFilterError listing valid names (or closest matches +
// pointer to /api/filters when the manuals list is large).
func (s *Searcher) resolveCollection(ctx context.Context, rawColl string, eligible []Source, r *resolvedOptions) error {
	wantLower := strings.ToLower(rawColl)
	aidNorm, aidNormOK := NormalizeStudyAid(rawColl)

	var (
		matchedSources []Source
		manualNames    []string
		bookNames      []string
		aidNames       []string
	)

	for _, src := range eligible {
		switch src {
		case SourceManuals:
			rows, err := s.DB.Pool.Query(ctx, `SELECT DISTINCT collection_id FROM manuals ORDER BY collection_id`)
			if err != nil {
				return fmt.Errorf("list manual collections: %w", err)
			}
			for rows.Next() {
				var c string
				if err := rows.Scan(&c); err != nil {
					rows.Close()
					return fmt.Errorf("scan manual collections: %w", err)
				}
				manualNames = append(manualNames, c)
				if strings.ToLower(c) == wantLower {
					r.ManualColl = c
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("list manual collections: %w", err)
			}
			if r.ManualColl != "" {
				matchedSources = append(matchedSources, SourceManuals)
			}
		case SourceBooks:
			rows, err := s.DB.Pool.Query(ctx, `SELECT DISTINCT collection FROM books ORDER BY collection`)
			if err != nil {
				return fmt.Errorf("list book collections: %w", err)
			}
			for rows.Next() {
				var c string
				if err := rows.Scan(&c); err != nil {
					rows.Close()
					return fmt.Errorf("scan book collections: %w", err)
				}
				bookNames = append(bookNames, c)
				if strings.ToLower(c) == wantLower {
					r.BookColl = c
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("list book collections: %w", err)
			}
			if r.BookColl != "" {
				matchedSources = append(matchedSources, SourceBooks)
			}
		case SourceStudyAids:
			rows, err := s.DB.Pool.Query(ctx, `SELECT DISTINCT aid_type FROM study_aids ORDER BY aid_type`)
			if err != nil {
				return fmt.Errorf("list study_aid types: %w", err)
			}
			for rows.Next() {
				var a string
				if err := rows.Scan(&a); err != nil {
					rows.Close()
					return fmt.Errorf("scan study_aid types: %w", err)
				}
				aidNames = append(aidNames, a)
				if strings.ToLower(a) == wantLower || (aidNormOK && a == aidNorm) {
					r.AidType = a
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("list study_aid types: %w", err)
			}
			if r.AidType != "" {
				matchedSources = append(matchedSources, SourceStudyAids)
			}
		}
	}

	if len(matchedSources) > 0 {
		r.Sources = matchedSources
		return nil
	}

	var sections []string
	if len(bookNames) > 0 {
		sections = append(sections, "books: "+strings.Join(bookNames, ", "))
	}
	if len(aidNames) > 0 {
		pretty := make([]string, 0, len(aidNames))
		for _, a := range aidNames {
			pretty = append(pretty, fmt.Sprintf("%s (%s)", StudyAidDisplayName(a), a))
		}
		sections = append(sections, "study_aids: "+strings.Join(pretty, ", "))
	}
	const maxManualSuggestions = 10
	if len(manualNames) > 0 {
		if len(manualNames) <= maxManualSuggestions {
			sections = append(sections, "manuals: "+strings.Join(manualNames, ", "))
		} else {
			near := closestNames(rawColl, manualNames, maxManualSuggestions)
			sections = append(sections, fmt.Sprintf(
				"manuals (closest of %d; call /api/filters or gospel_list(type=\"filters\") for all): %s",
				len(manualNames), strings.Join(near, ", "),
			))
		}
	}
	if len(sections) == 0 {
		return &InvalidFilterError{Msg: fmt.Sprintf("unknown collection %q; no collections are indexed for the selected sources", rawColl)}
	}
	return &InvalidFilterError{Msg: fmt.Sprintf("unknown collection %q; valid collections: %s", rawColl, strings.Join(sections, "; "))}
}

// Filters returns the live filter catalog from the database, ordered
// canonically for scriptures and alphabetically for collections.
func (s *Searcher) Filters(ctx context.Context) (*FilterCatalog, error) {
	cat := &FilterCatalog{
		Modes:   []string{string(ModeHybrid), string(ModeKeyword), string(ModeSemantic)},
		Sources: []string{"scriptures", "talks", "manuals", "books", "study_aids"},
	}

	// Scriptures: volume + book counts, arranged in canonical order.
	rows, err := s.DB.Pool.Query(ctx, `SELECT volume, book, COUNT(*) FROM scriptures GROUP BY volume, book`)
	if err != nil {
		return nil, fmt.Errorf("filters scriptures: %w", err)
	}
	verseCounts := map[string]map[string]int{}
	for rows.Next() {
		var vol, bk string
		var n int
		if err := rows.Scan(&vol, &bk, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if verseCounts[vol] == nil {
			verseCounts[vol] = map[string]int{}
		}
		verseCounts[vol][bk] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	seenVol := map[string]bool{}
	for _, vdef := range canonicalVolumes {
		bmap := verseCounts[vdef.slug]
		if len(bmap) == 0 {
			continue
		}
		seenVol[vdef.slug] = true
		vi := VolumeInfo{Slug: vdef.slug, Name: vdef.name}
		seenBook := map[string]bool{}
		for _, bdef := range vdef.books {
			if n, ok := bmap[bdef.slug]; ok {
				seenBook[bdef.slug] = true
				vi.Books = append(vi.Books, BookInfo{Slug: bdef.slug, Name: bdef.name, Verses: n})
			}
		}
		// Include any extra DB books not in the canonical table, sorted.
		var extra []string
		for bk := range bmap {
			if !seenBook[bk] {
				extra = append(extra, bk)
			}
		}
		sort.Strings(extra)
		for _, bk := range extra {
			vi.Books = append(vi.Books, BookInfo{Slug: bk, Name: BookDisplayName(bk), Verses: bmap[bk]})
		}
		cat.Scriptures.Volumes = append(cat.Scriptures.Volumes, vi)
	}
	// Any non-standard volumes present in DB.
	var extraVols []string
	for vol := range verseCounts {
		if !seenVol[vol] {
			extraVols = append(extraVols, vol)
		}
	}
	sort.Strings(extraVols)
	for _, vol := range extraVols {
		vi := VolumeInfo{Slug: vol, Name: VolumeDisplayName(vol)}
		var bks []string
		for bk := range verseCounts[vol] {
			bks = append(bks, bk)
		}
		sort.Strings(bks)
		for _, bk := range bks {
			vi.Books = append(vi.Books, BookInfo{Slug: bk, Name: BookDisplayName(bk), Verses: verseCounts[vol][bk]})
		}
		cat.Scriptures.Volumes = append(cat.Scriptures.Volumes, vi)
	}
	if cat.Scriptures.Volumes == nil {
		cat.Scriptures.Volumes = []VolumeInfo{}
	}

	// Talks: min and max year.
	if err := s.DB.Pool.QueryRow(ctx, `SELECT COALESCE(MIN(year), 0), COALESCE(MAX(year), 0) FROM talks`).
		Scan(&cat.Talks.MinYear, &cat.Talks.MaxYear); err != nil {
		return nil, fmt.Errorf("filters talks: %w", err)
	}

	// Manuals collections.
	mrows, err := s.DB.Pool.Query(ctx, `SELECT collection_id, COUNT(*) FROM manuals GROUP BY collection_id ORDER BY collection_id`)
	if err != nil {
		return nil, fmt.Errorf("filters manuals: %w", err)
	}
	cat.Collections.Manuals = []CollectionInfo{}
	for mrows.Next() {
		var c string
		var n int
		if err := mrows.Scan(&c, &n); err != nil {
			mrows.Close()
			return nil, err
		}
		cat.Collections.Manuals = append(cat.Collections.Manuals, CollectionInfo{Slug: c, Entries: n})
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, fmt.Errorf("filters manuals: %w", err)
	}

	// Books collections.
	brows, err := s.DB.Pool.Query(ctx, `SELECT collection, COUNT(*) FROM books GROUP BY collection ORDER BY collection`)
	if err != nil {
		return nil, fmt.Errorf("filters books: %w", err)
	}
	cat.Collections.Books = []CollectionInfo{}
	for brows.Next() {
		var c string
		var n int
		if err := brows.Scan(&c, &n); err != nil {
			brows.Close()
			return nil, err
		}
		cat.Collections.Books = append(cat.Collections.Books, CollectionInfo{Slug: c, Entries: n})
	}
	brows.Close()
	if err := brows.Err(); err != nil {
		return nil, fmt.Errorf("filters books: %w", err)
	}

	// Study aids.
	arows, err := s.DB.Pool.Query(ctx, `SELECT aid_type, COUNT(*) FROM study_aids GROUP BY aid_type ORDER BY aid_type`)
	if err != nil {
		return nil, fmt.Errorf("filters study_aids: %w", err)
	}
	cat.Collections.StudyAids = []CollectionInfo{}
	for arows.Next() {
		var a string
		var n int
		if err := arows.Scan(&a, &n); err != nil {
			arows.Close()
			return nil, err
		}
		cat.Collections.StudyAids = append(cat.Collections.StudyAids, CollectionInfo{
			Slug: a, Name: StudyAidDisplayName(a), Entries: n,
		})
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return nil, fmt.Errorf("filters study_aids: %w", err)
	}

	return cat, nil
}
