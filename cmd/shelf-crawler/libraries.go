package main

// washington: the public OverDrive libraries `seed` (and `run` with SEED_KEYS=all) adds; keys checked against the live API, Nov 2026.
// Most small Washington libraries (Whatcom, Bellingham, Walla Walla, Port Townsend, Camas, Anacortes, the San Juans...) lend through
// the Washington Anytime Library consortium (`anytime-puyallup`; `anytime` is the same collection). The index holds at most 52 libraries.
var washington = [][2]string{
	{"kcls", "King County Library System"},
	{"spl", "Seattle Public Library"},
	{"piercecounty", "Pierce County Library System"},
	{"tacoma", "Tacoma Public Library"},
	{"anytime-puyallup", "Washington Anytime Library"},
	{"sno-isle", "Sno-Isle Libraries"},
	{"scld", "Spokane County Library District"},
	{"spokanelibrary", "Spokane Public Library"},
	{"fortvancouver", "Fort Vancouver Regional Libraries"},
	{"timberland", "Timberland Regional Library"},
	{"krl", "Kitsap Regional Library"},
	{"everett", "Everett Public Library"},
	{"midcolumbialibraries", "Mid-Columbia Libraries"},
	{"ncwlibraries", "NCW Libraries"},
	{"yvl", "Yakima Valley Libraries"},
}
