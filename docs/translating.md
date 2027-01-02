# Translating the panel

This page is for people who want to have the panel in another language. You need no knowledge of Go, but [Go itself](https://go.dev/doc/install), git and an editor. The panel offers a language only when all of it is translated, so begin only if you want to finish it, or with somebody else.

## Adding a language

1. Open an issue at GitHub that says which language you begin with, so that nobody else does the same work.
2. Run `make language TAG=de` with the tag of your language. That makes the directory `internal/web/texts/de` with the file `language.json`. If the command says that there is no rule for the language, see [Plurals](#plurals).
3. Fill in `language.json`, see [Names, dates and lists](#names-dates-and-lists).
4. Translate the files in `internal/web/texts/en` one by one, into files of the same name in the directory of your language. `common.json`, `layout.json` and `login.json` are a good beginning, because their words are on many pages. The names on the left stay as they are, and so does the order.
5. When a file is done, run `make language TAG=de DONE=login`, or `DONE="login account"` for several, or `DONE=all`. That notes in `translated.json`, for each text of the file that has no note yet, that it was made from the English files as they are in your copy at that moment. So do it **before you take over a newer version of the panel** with `git pull` or `git merge`: an English text that has changed on the way would otherwise count as the one that you have translated. Never write into that file yourself. A text without a note is shown in English.
6. Run `make language TAG=de` as often as you like. It names what is missing, what is wrong and what is not noted, and says how much is done.
7. Look at the pages, see [Looking at the result](#looking-at-the-result).
8. Send what you have as a pull request. That is the only way in: every translation is read before it becomes part of the program. A part of a language is welcome as well, because nobody sees it as long as `finished` is `no`.

The tag is that of [BCP 47](https://www.w3.org/International/questions/qa-choosing-language-tags): `de`, or `pt-BR` if the language of one country is meant, and `zh-Hans`, `zh-Hant`, `sr-Latn` or `sr-Cyrl` if it is written in two scripts. A browser that asks for `de-AT` gets `de`, one that asks for `zh-TW` gets `zh-Hant`, and one that asks for `pt-AO` gets `pt-PT`. If browsers ask for your language by another tag than the one that you give, `make language` names the right one.

## What a text can have

| In the file | On the page |
|---|---|
| `{site}` | A value, such as the name of a site. It keeps its name, and can stand elsewhere in the sentence. |
| `**never**` | Bold text. |
| `` `sudo reboot` `` | A command, a path or a setting. It is never translated. |
| `[the page Jobs](jobs)` | A link. Translate the words between `[` and `]`, and keep what is between `(` and `)`. |

A text that begins with a title, bold and with a colon at its end (`**Stays:** its settings.`), needs such a title in your language as well, with a space behind it and no other colon in it: a question shows its points by these titles.

`internal/web/texts/notes.json` says for many texts where they stand and what their values are, where nobody can see that from the text: whether "Failed" is the state of a backup or of a service, and what a word within a sentence belongs to. If your language has another word for two places that share a text, say so in an issue, and it gets a second one.

A translation has the same values, links and commands as the English text, or `make language` says what differs. There is no HTML, no text begins or ends with a space, and none has two spaces in a row. Signs that nobody sees are refused, but for the two that join or part letters, as Persian needs them. Bold text can be left out or added.

Translate the meaning and not the words, and write as briefly as the English text does. Questions before something is changed or deleted need the most care: somebody confirms exactly what they say. If the English text is unclear or wrong, say so in an issue.

## Messages of the server

`agent.json` has what the server says: how something is, such as that a file is missing, and why it has refused something or has failed. The server says it in English, and the panel finds the sentence in this file and shows yours. Some things are special:

- Most sentences begin with a small letter and have no full stop, because they stand in a list, behind a colon or within another sentence. Write yours the same way. The panel makes the first letter large and adds the full stop where the sentence stands alone.
- `{reason}` is another sentence of this file, or the words of a program in English. So put it where a whole sentence can stand, such as behind a colon or "because".
- `{thing}` is something that can be installed. Some of these have words of their own, such as `thing_extension`, so put it where it needs no ending: "{thing}: ...".
- `{span}` is how long something took, see the three sentences that begin with `span`.
- If the English sentence begins with a value, begin yours with it as well where that is good style, such as "{program}: ...". It can stand behind a colon, and nobody can tell then whether it needs a large letter.
- As long as a language has no `agent.json`, all of these messages are in English there. Once it has one, a finished language needs all of them.

## Plurals

A text that depends on a number has a form for each kind of number that the language knows. English has two:

```json
"backups": {"one": "{n} backup", "other": "{n} backups"}
```

Your language can have others, by the [rules of Unicode](https://www.unicode.org/cldr/charts/49/supplemental/language_plural_rules.html), and `make language` names them. Polish has four, for 1, 2, 5 and fractions:

```json
"backups": {"one": "{n} kopia", "few": "{n} kopie", "many": "{n} kopii", "other": "{n} kopii"}
```

Write all of them, also one that is only for fractions, and one that looks like another. `{n}` may be missing in a form for one single number ("a backup"), or in all forms. It may stand in every form, also where the English text does not have it: in Ukrainian, `one` is for 21 and 31 as well, so "a site" would be wrong there.

The rules are in `internal/web/texts/plurals.go`. If yours is not there, add it, with the examples of the same release of Unicode's rules in `plurals_test.go`, or ask for it in an issue.

## Names, dates and lists

`language.json` is the only file that has to be complete from the beginning.

| Name | What it is |
|---|---|
| `name` | How the language calls itself: "Deutsch", not "German". |
| `direction` | `ltr`, or `rtl` if it is written from right to left. |
| `finished` | `no` until the whole language is there and somebody has looked at it, and then `yes`. |
| `months` | Twelve months, with one space between them, short and in the form that they have in a date. If your language writes them as numbers, `1 2 3 4 5 6 7 8 9 10 11 12`. |
| `day`, `time`, `lately` | The forms of a date, in any order: `{year}年{month}月{day}日`. In `time`, keep the word UTC: the browser writes its own time zone there. |
| `and` | The end of a list: "a, b and c". |
| `comma`, `semicolon` | What stands between the other things of a list. |
| `sentences` | What stands between two sentences, which is a space in most languages. |
| `thousands` | The sign in 1,240: a comma, a point, an apostrophe or a space at which no line ends (`\u00a0`, or the narrow `\u202f`). |
| `thousands_from` | The least number that gets this sign: `1000`, `10000` if your language writes 1240 without one, or `never`. |
| `decimal` | The sign in 1.5: a point or a comma. |
| `size` | A size such as 1.2 GB, of its `{number}` and its `{unit}`. If your language has a space there, take one at which no line ends. |
| `size_units` | Five units, separated by spaces: a byte and the four larger ones, such as `o Ko Mo Go To`. |
| `size_unknown` | What stands in place of a size that is not known. |
| `percent` | A share: `{number}%`, or with a space at which no line ends. |
| `quoted` | A name in quotation marks, such as `„{words}”`: one mark on each side, and at most a space at which no line ends. The other texts have no marks around these names. |

Digits are 0 to 9 in every language.

## What stays English

These are not in the files, and a page in another language marks them for screen readers: the lines in the logs of jobs, what other programs say, commands, the audit log, mails and `simple-panel status`. The pages of the documentation are English until somebody translates them, see [The documentation](#the-documentation). The names of programs such as nginx or MariaDB stay as well.

## Looking at the result

`make docs UNFINISHED=de OUT=/tmp/de` makes the site of the documentation with your language, also when it is not finished. Open `/tmp/de/docs/de/index.html` in a browser for the pages, and `/tmp/de/docs/de/demo/index.html` for a demo of the panel. What is missing is English there.

A panel on a server of your own shows the language with this. Build and install the package as the [README](../README.md) says, run `sudo systemctl edit simple-panel`, add these lines, and then run `sudo systemctl restart simple-panel`:

```ini
[Service]
Environment=SIMPLE_PANEL_UNFINISHED_LANGUAGES=de
```

The language is then in the list on the page **Account**, as "not finished", and every browser that asks for it gets it.

## When the panel changes

A new text of the panel is missing in every translation at first, and one that has changed may say something else than its translation. The panel then shows it in English, because nobody may confirm something that is not what happens. `make language TAG=de` names both. Translate them, or see that your text still fits, and then note it: `make language TAG=de DONE=backups.next`, with the name of the file and of the text. The command then shows the English words that this counts for. `DONE=backups` and `DONE=all` leave such a text alone, because somebody has to have looked at it.

A text whose name is gone from the English file is shown nowhere any more. `make language` names it: delete it, or give it the new name.

A test fails for each finished language as long as one of its texts is missing or behind. So whoever changes a text changes it there as well, or asks for help in the pull request.

## The documentation

The pages of the documentation are in `docs/`, and those of a language in a directory there: `docs/de/backups.md` is `docs/backups.md` in German. Begin with them once the texts of the panel are translated, because the pages name its tabs, buttons and fields. `releasing.md` and this page are only in English. The panel shows the pages that there are to everybody who has it in your language, and the English one, with a line that says so, for each that is missing.

1. Translate the pages one by one, under the same names. `README.md` is the overview.
2. Run `make translated-docs TAG=de`. It says which pages are missing and what is wrong with the others.
3. When a page is done, run `make translated-docs TAG=de DONE=backups`, with several names as `DONE="backups sites"`. That notes in `docs/de/translated.json` from which English page yours was made. Never write into that file yourself. `DONE=all` notes every page that is not noted yet. Note your pages before you pull a newer version: the note is about the English pages as they are on your computer at that moment.

**These are the same as in the English page, in the same order:** the headings with their level, and below each heading the blocks of code, the numbered lists, and the rows and columns of tables. Comments in a block of code can be translated, where nothing else can be meant: not within quotation marks, and not below the beginning of a here-document. Commands, paths and settings within a sentence stay as they are. If a part of your page has more or fewer paragraphs or items of a list than the English one, the command says so. That can be right, but something may be missing.

**Links stay as they are,** also what stands after the `#`: `[Eine Website wiederherstellen](backups.md#restoring-a-site)`. The headings of your page get the anchors of the English ones, the first the first one and so on. So a link leads to the same place in every language. GitHub does not know that: if you look at your page there, a link with a `#` leads to the top of the other page.

**Names of the panel** are bold, and written exactly as the panel has them in your language: look for the English words in `internal/web/texts/en`, and take what stands under the same name in your files. Bold text that is no name ends with a punctuation mark, or begins with a small letter. What `simple-panel status`, a mail or a command says is English in every language, so quote it in English and say what it means.

Each paragraph and each item of a list is one line in the file, however long it is. There is no HTML and there are no images.

### When an English page changes

A change of an English page does not wait for the translations, and no test fails because of it. From then on your page counts as behind, and a line at its top says that it may be out of date, with a link to the English page. That ends when somebody has looked at it: `make translated-docs TAG=de` lists such pages and shows which words have changed. Change your page, and note it by its name: `DONE=backups`. If the change means nothing for your page, note it as well. `DONE=all` leaves such pages out, so that no change is overlooked.

If your page has a command, a path, a setting, an address or a bold name that is not in the present English page or in the panel any more, or if the English page has a new command, readers get the English page until yours is noted again. Nobody is to run an old command, for example for a restore.

### When an English page gets another name or goes

No translation has to be changed for that. Links to the old name become plain text in the translations that are behind, and `make translated-docs TAG=de` names the file that is left over.

- **The page has another name:** until somebody renames the translation too, readers get the English page. To keep the translation, run `git mv docs/de/redis.md docs/de/valkey.md` for each language, and change the name of the page in its `translated.json`. This is the only change there by hand.
- **The page is gone:** delete the file of each language as well, now or later.

### Where your pages are shown

The panel has them for everybody who uses it in your language. The site of the documentation has them in `docs/de/` with the next release once `finished` in `language.json` is `yes`, together with a demo in your language. Its home page is only in English.
