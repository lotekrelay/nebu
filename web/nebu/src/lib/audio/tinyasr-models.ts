import type { Option } from '#lib/ui/fields/types.js';

export const TINYASR_REF = '8bdecc4d2bdd3eb53f3c7961372f8b102ea86dd0';

export const TINYASR_SOURCES = [
	`https://raw.githubusercontent.com/dkaraush/tinyasr/${TINYASR_REF}`,
	'https://dkaraush.github.io/tinyasr'
] as const;

export const TINYASR_SAMPLE_RATE = 16_000;

export type TinyAsrModel = {
	file: string;
	name: string;
	langs: readonly string[];
	mb: number;
};

export type TinyAsrWord = {
	text: string;
	start: number;
	end: number;
	join?: boolean;
};

export type TinyAsrEvent =
	| { type: 'commit'; words: TinyAsrWord[] }
	| { type: 'replace'; words: TinyAsrWord[] }
	| { type: 'partial'; open: TinyAsrWord[]; tail: TinyAsrWord[] }
	| { type: 'eou'; at: number; p: number };

export const TINYASR_MODELS: readonly TinyAsrModel[] = [
	{ file: 'en-ru-uk.tzf', name: 'English, Russian, Ukrainian', langs: ['en', 'ru', 'uk'], mb: 33.4 },
	{ file: 'en-es-it-pt.tzf', name: 'Spanish, Italian, Portuguese', langs: ['es', 'it', 'pt'], mb: 32.2 },
	{ file: 'fr-de.tzf', name: 'French, German', langs: ['fr', 'de'], mb: 32.3 },
	{ file: 'zh.tzf', name: 'Chinese', langs: ['zh-Hans', 'zh-Hant'], mb: 37.2 },
	{ file: 'ja.tzf', name: 'Japanese', langs: ['ja', 'ja-Hira', 'ja-Kana'], mb: 37.0 },
	{ file: 'ko.tzf', name: 'Korean', langs: ['ko'], mb: 36.0 },
	{ file: 'ar.tzf', name: 'Arabic', langs: ['ar', 'ar-EG', 'ar-Levantine', 'ar-Gulf', 'ar-IQ', 'ar-MA', 'ar-DZ', 'ar-TN', 'ar-LY', 'ar-SD', 'ar-YE', 'ar-MR'], mb: 31.3 },
	{ file: 'hi-mr-ur.tzf', name: 'Hindi, Marathi, Urdu', langs: ['hi', 'hi-Deva', 'mr', 'mr-Deva', 'ur'], mb: 31.8 },
	{ file: 'nl-sv-no-da-is-af.tzf', name: 'Dutch, Swedish, Norwegian, Danish, Icelandic, Afrikaans', langs: ['nl', 'sv', 'no-Bokmål', 'no-Nynorsk', 'da', 'is', 'af'], mb: 36.5 },
	{ file: 'pl-cs-sk.tzf', name: 'Polish, Czech, Slovak', langs: ['pl', 'cs', 'sk'], mb: 31.8 },
	{ file: 'bg-sr-hr-bs-sl-mk.tzf', name: 'South Slavic', langs: ['bg', 'sr', 'sr_latn', 'hr', 'bs', 'sl', 'mk'], mb: 35.8 },
	{ file: 'id-ms.tzf', name: 'Indonesian, Malay', langs: ['id', 'ms'], mb: 31.3 },
	{ file: 'tr-az.tzf', name: 'Turkish, Azerbaijani', langs: ['tr', 'az'], mb: 31.3 },
	{ file: 'vi.tzf', name: 'Vietnamese', langs: ['vi'], mb: 35.1 },
	{ file: 'fa.tzf', name: 'Persian', langs: ['fa'], mb: 35.8 },
	{ file: 'he.tzf', name: 'Hebrew', langs: ['he'], mb: 36.1 },
	{ file: 'el.tzf', name: 'Greek', langs: ['el'], mb: 34.2 },
	{ file: 'hu-fi-et.tzf', name: 'Hungarian, Finnish, Estonian', langs: ['hu', 'fi', 'et'], mb: 36.2 },
	{ file: 'ro-sq.tzf', name: 'Romanian, Albanian', langs: ['ro', 'sq'], mb: 35.1 },
	{ file: 'th-lo.tzf', name: 'Thai, Lao', langs: ['th', 'lo'], mb: 35.1 },
	{ file: 'bn.tzf', name: 'Bengali', langs: ['bn'], mb: 34.2 },
	{ file: 'gu-bn-pa-si-or-as.tzf', name: 'Gujarati, Punjabi, Sinhala, Odia, Assamese', langs: ['gu', 'pa', 'si', 'or', 'as'], mb: 36.5 },
	{ file: 'ta-te-kn-ml.tzf', name: 'Tamil, Telugu, Kannada, Malayalam', langs: ['ta', 'te', 'kn', 'ml'], mb: 37.0 },
	{ file: 'yue.tzf', name: 'Cantonese', langs: ['yue'], mb: 37.9 },
	{ file: 'uz.tzf', name: 'Uzbek', langs: ['uz-Latn', 'uz-Latin-Russian', 'uz-Cyrl'], mb: 34.2 },
	{ file: 'kk-ky.tzf', name: 'Kazakh, Kyrgyz', langs: ['kk', 'ky'], mb: 36.0 },
	{ file: 'ka-hy.tzf', name: 'Georgian, Armenian', langs: ['ka', 'hy'], mb: 35.1 },
	{ file: 'lt-lv.tzf', name: 'Lithuanian, Latvian', langs: ['lt', 'lv'], mb: 35.1 },
	{ file: 'ku.tzf', name: 'Kurdish', langs: ['ku-Kurmanji', 'ku-Sorani'], mb: 35.1 },
	{ file: 'tt-ba.tzf', name: 'Tatar, Bashkir', langs: ['tt', 'ba'], mb: 36.0 },
	{ file: 'mn.tzf', name: 'Mongolian', langs: ['mn'], mb: 35.0 },
	{ file: 'tg.tzf', name: 'Tajik', langs: ['tg'], mb: 35.0 },
	{ file: 'tk.tzf', name: 'Turkmen', langs: ['tk'], mb: 35.0 },
	{ file: 'am.tzf', name: 'Amharic', langs: ['am'], mb: 35.0 },
	{ file: 'be.tzf', name: 'Belarusian', langs: ['be'], mb: 35.1 },
	{ file: 'en-km.tzf', name: 'Khmer', langs: ['km'], mb: 30.1 },
	{ file: 'my.tzf', name: 'Burmese', langs: ['my'], mb: 34.2 }
];

const ENGLISH_NAMES: Record<string, string> = {
	af: 'Afrikaans',
	am: 'Amharic',
	ar: 'Arabic',
	as: 'Assamese',
	az: 'Azerbaijani',
	ba: 'Bashkir',
	be: 'Belarusian',
	bg: 'Bulgarian',
	bn: 'Bengali',
	bs: 'Bosnian',
	cs: 'Czech',
	da: 'Danish',
	de: 'German',
	el: 'Greek',
	en: 'English',
	es: 'Spanish',
	et: 'Estonian',
	fa: 'Persian',
	fi: 'Finnish',
	fr: 'French',
	gu: 'Gujarati',
	he: 'Hebrew',
	hi: 'Hindi',
	hr: 'Croatian',
	hu: 'Hungarian',
	hy: 'Armenian',
	id: 'Indonesian',
	is: 'Icelandic',
	it: 'Italian',
	ja: 'Japanese',
	ka: 'Georgian',
	kk: 'Kazakh',
	km: 'Khmer',
	kn: 'Kannada',
	ko: 'Korean',
	ku: 'Kurdish',
	ky: 'Kyrgyz',
	lo: 'Lao',
	lt: 'Lithuanian',
	lv: 'Latvian',
	mk: 'Macedonian',
	ml: 'Malayalam',
	mn: 'Mongolian',
	mr: 'Marathi',
	ms: 'Malay',
	my: 'Burmese',
	nl: 'Dutch',
	no: 'Norwegian',
	or: 'Odia',
	pa: 'Punjabi',
	pl: 'Polish',
	pt: 'Portuguese',
	ro: 'Romanian',
	ru: 'Russian',
	si: 'Sinhala',
	sk: 'Slovak',
	sl: 'Slovenian',
	sq: 'Albanian',
	sr: 'Serbian',
	sv: 'Swedish',
	ta: 'Tamil',
	te: 'Telugu',
	tg: 'Tajik',
	th: 'Thai',
	tk: 'Turkmen',
	tr: 'Turkish',
	tt: 'Tatar',
	uk: 'Ukrainian',
	ur: 'Urdu',
	uz: 'Uzbek',
	vi: 'Vietnamese',
	yue: 'Cantonese',
	zh: 'Chinese'
};

const ALIASES: Record<string, string> = {
	nb: 'no-Bokmål',
	nn: 'no-Nynorsk',
	'zh-cn': 'zh-Hans',
	'zh-sg': 'zh-Hans',
	'zh-tw': 'zh-Hant',
	'zh-hk': 'zh-Hant',
	'zh-mo': 'zh-Hant',
	kmr: 'ku-Kurmanji',
	ckb: 'ku-Sorani',
	iw: 'he',
	in: 'id',
	mandarin: 'zh-Hans',
	cantonese: 'yue',
	farsi: 'fa'
};

const codeIndex = new Map<string, { model: TinyAsrModel; lang: string }>();
const baseIndex = new Map<string, { model: TinyAsrModel; lang: string }>();
const nameIndex = new Map<string, string>();

for (const model of TINYASR_MODELS) {
	for (const lang of model.langs) {
		const lower = lang.toLowerCase();
		if (!codeIndex.has(lower)) codeIndex.set(lower, { model, lang });
		const base = lower.split(/[-_]/)[0] ?? lower;
		if (!baseIndex.has(base)) baseIndex.set(base, { model, lang });
	}
}
for (const [code, name] of Object.entries(ENGLISH_NAMES)) {
	nameIndex.set(name.toLowerCase(), code);
}

// Primary candidate code per language for tinylid_detect
export const TINYASR_LID_CANDIDATES: string = [...baseIndex.values()]
	.map((entry) => entry.lang)
	.filter((code, idx, arr) => arr.indexOf(code) === idx)
	.join(',');

export type TinyAsrTarget = {
	model: TinyAsrModel;
	lang: string;
};

export function resolveTinyAsrTarget(input?: string): TinyAsrTarget {
	const raw = (input ?? '').trim();
	if (raw && raw.toLowerCase() !== 'auto') {
		const lower = raw.toLowerCase();
		const exact = codeIndex.get(lower);
		if (exact) return exact;
		const alias = ALIASES[lower] ?? nameIndex.get(lower);
		if (alias) {
			const hit = codeIndex.get(alias.toLowerCase()) ?? baseIndex.get(alias.toLowerCase());
			if (hit) return hit;
		}
		const base = lower.split(/[-_]/)[0] ?? '';
		const byBase = baseIndex.get(base);
		if (byBase) return byBase;
	}
	return codeIndex.get('en')!;
}

export function defaultBrowserLang(): string {
	if (typeof navigator === 'undefined') return 'en';
	const nav = (navigator.language || '').trim();
	if (!nav) return 'en';
	const lower = nav.toLowerCase();
	if (ALIASES[lower]) return ALIASES[lower];
	const exact = codeIndex.get(lower);
	if (exact) return exact.lang;
	const base = lower.split('-')[0] ?? '';
	return baseIndex.get(base)?.lang ?? 'en';
}

export function languageLabel(code: string): string {
	if (code === 'auto') return 'Auto-detect';
	const parts = code.split(/[-_]/);
	const base = (parts[0] ?? code).toLowerCase();
	const name = ENGLISH_NAMES[base] ?? code;
	if (parts.length <= 1) return name;
	const suffix = parts.slice(1).join(' ');
	const nice: Record<string, string> = {
		Hans: 'Simplified',
		Hant: 'Traditional',
		Hira: 'Hiragana',
		Kana: 'Katakana',
		Latn: 'Latin',
		latn: 'Latin',
		Cyrl: 'Cyrillic',
		Deva: 'Devanagari'
	};
	return `${name} (${nice[suffix] ?? suffix})`;
}

let cachedOptions: Option<string>[] | undefined;

export function tinyAsrLanguageOptions(): Option<string>[] {
	if (cachedOptions) return cachedOptions;
	const options: Option<string>[] = [{ value: 'auto', label: 'Auto-detect', description: 'Detect spoken language automatically (+4 MB)' }];
	const langItems: Option<string>[] = [];
	for (const model of TINYASR_MODELS) {
		for (const lang of model.langs) {
			langItems.push({ value: lang, label: languageLabel(lang), description: `${lang} · ~${Math.round(model.mb)} MB` });
		}
	}
	langItems.sort((a, b) => a.label.localeCompare(b.label));
	cachedOptions = [...options, ...langItems];
	return cachedOptions;
}

export function joinTinyAsrWords(words: readonly TinyAsrWord[]): string {
	let out = '';
	for (const w of words) {
		if (!w.text) continue;
		if (w.text === '\n' || w.text === '\n\n') {
			out += w.text;
			continue;
		}
		if (out && !out.endsWith('\n') && !out.endsWith(' ') && !w.join) out += ' ';
		out += w.text;
	}
	return out.trim();
}
