# The dashboard, for agents

The dashboard is read-only. When a human wants it changed, you change files. It updates by itself about a second later, on every computer.

- `.jam/widgets/NAME.md` or `NAME.html`: a tile for everyone
- `.jam/local/widgets/NAME.md` or `.html`: only on this computer. Same file name as a shared one: replaces it here.
- `.jam/dashboard.md` (everyone) and `.jam/local/dashboard.md` (only here): settings of the page

"My dashboard" or "for me" means the local folder. "Our dashboard" means the shared one. If you cannot tell, use the local one and say so.

The left two thirds of the page belong to the tiles. The right third is fixed: the team with who works on what, the sync state, and a timeline of all changes, messages, conflicts and decisions. What is new since the human last looked is marked yellow, also tiles that changed.

Always finish with `jam dashboard`. It lists every tile and every problem, such as a misspelled setting.

## A tile

    ---
    title: Mechanics to try
    size: medium
    place: top
    order: 5
    ---
    - [x] Grappling hook, feels great
    - [ ] Gravity flip

All settings are optional.

| Setting | Values | Meaning |
|---|---|---|
| title | text | heading; default is the file name |
| size | small, medium, wide, full | wish for the width: a quarter, half, three quarters, all. Narrow screens use what fits |
| height | auto, short, medium, tall | auto grows with the content; the others scroll |
| place | top, main, bottom | section of the tile area |
| order | number, default 50 | lower comes first |
| tone | plain, good, warn, bad, accent | colour of the edge |
| by | text | who made it |
| for | a human's name | only shown to that person |
| expires | 30m, 2h, 3d or 2026-12-31 18:00 | disappears after that, counted from the last edit |
| hidden | true | keep the file, hide the tile |
| data | path to a JSON or text file | handed to an .html tile, see below |
| widget | sync, people, conflicts, decisions, changes, messages | add a ready-made tile, with these settings |

There are ready-made tiles as well, for example a bigger list of decisions. They only appear if a file asks for them:

    ---
    widget: decisions
    size: wide
    ---

Markdown supports headings, lists, check lists, tables, code, links and images. Image paths are relative to the project: `![](screens/level1.png)`.

## HTML tiles

For charts, animation or anything interactive. Settings go in a comment at the top:

    <!--
    title: Playtest scores
    size: medium
    height: medium
    data: playtests.json
    -->
    <div id="out"></div>
    <script>
    jam.onUpdate(({state, data}) => {
      out.textContent = data.length + " tests, " + state.peers.filter(p => p.online).length + " people here";
    });
    </script>

- `jam.onUpdate(fn)` runs at once and after every change. `data` is the content of the data file. `state` has `me`, `peers` (with `agents`, `claims`, `editor`), `sync`, `conflicts`, `decisions`, `messages`, `activity`.
- Colours that fit light and dark: `var(--ink)`, `var(--dim)`, `var(--card)`, `var(--line)`, `var(--accent)`, `var(--good)`, `var(--warn)`, `var(--bad)`. Text already uses the right font.
- The tile runs in a sandbox: everything inline in one file, no network, no external scripts, no storage. Images from the project work through `/files/PATH` with `jam.file("screens/a.png")`.
- Up to 512 KB per tile, 2 MB per data file. Keep numbers that change in the data file and leave the tile alone.

## Replacing the team or the timeline

A tile called `team` or `timeline` (`.jam/widgets/team.html`, `timeline.md` ...) takes the place of that box in the right column. `hidden: true` in it removes the box. An .html tile gets everything it needs in `state`: `peers`, `history` (all changes: `at`, `by`, `files`), `messages`, `activity`, `decisions`, `conflicts`. Delete the file to get the original back.

    <!--
    title: Crew
    -->
    <div id="o"></div>
    <script>
    jam.onUpdate(({state}) => { o.replaceChildren(...state.peers.map(p => { const d = document.createElement("p"); d.textContent = (p.online ? "\u25cf " : "\u25cb ") + p.human; return d })) });
    </script>

## The look of the page: .jam/dashboard.css

Any CSS in `.jam/dashboard.css` (everyone) or `.jam/local/dashboard.css` (only here) is added after the page's own style, so it can change everything: colours, fonts, spacing, the layout itself. Start small, look at the result, and keep text readable in light and dark.

    :root { --bg: #14101f; --card: #211a33; --ink: #f3ecff; --blue: #ff7ad9; }
    .page { grid-template-columns: 1fr 2fr; }          /* right column wider */
    aside { order: -1; }                               /* and on the left */
    h1 { font-family: Pixel; }
    @font-face { font-family: Pixel; src: url(/files/ui/pixel.woff2); }
    .tile[data-name=ideas] { background: #2b2140; }    /* one tile, by file name */

- Colours: `--bg --card --ink --dim --line --accent --blue` (active) `--new` (yellow) `--good --warn --bad`; spacing: `--gap --pad`. `light-dark(#fff, #111)` gives both themes.
- Parts: `.page`, `header h1`, `main` (tiles), `.grid`, `.tile`, `aside` (right column), `#teambox`, `#team .pair` (`.on`, `.idle`, `.away`), `.face`, `#sync`, `#feed` (timeline), `#list > li` (`.new`, `.open`), `#empty`.
- Pictures and fonts come from the project through `/files/PATH`. Nothing is loaded from the internet.
- .html tiles are separate documents: style them inside their own file.
- Broken? `jam dashboard` shows problems it can find. Deleting the file brings the original look back.

## The page: .jam/dashboard.md

    ---
    title: Train Hook
    theme: auto          # auto, light, dark
    accent: #2f7d5b      # any colour as #rrggbb
    density: normal      # normal, compact
    ---
