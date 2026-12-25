# Windows Terminal — Nord color scheme

Windows Terminal lives on the Windows side, so the Linux dotfiles installer
does not touch it. Paste the **Nord** scheme below into `settings.json` and
point your Linux/WSL profile at it so the terminal palette matches the Nord
Dark configs (`bat`, `btop`, `fish`, `glow`, `atuin`, `k9s`, `starship`,
`lazygit`, `tmux`, `nvim`).

## `settings.json` location

```text
C:\Users\<you>\AppData\Local\Packages\Microsoft.WindowsTerminal_8wekyb3d8bbwe\LocalState\settings.json
```

- The `8wekyb3d8bbwe` suffix is constant for the stable MSIX build.
- For Windows Terminal **Preview** the folder is
  `Microsoft.WindowsTerminalPreview_8wekyb3d8bbwe`.
- Preserve **UTF-8 with BOM** when saving so Windows Terminal parses the file
  cleanly.

## Nord scheme

Paste this object into the top-level `"schemes"` array:

```json
{
    "name": "Nord",
    "background": "#2E3440",
    "foreground": "#D8DEE9",
    "cursorColor": "#D8DEE9",
    "selectionBackground": "#434C5E",
    "black": "#3B4252",
    "brightBlack": "#4C566A",
    "red": "#BF616A",
    "brightRed": "#BF616A",
    "green": "#A3BE8C",
    "brightGreen": "#A3BE8C",
    "yellow": "#EBCB8B",
    "brightYellow": "#EBCB8B",
    "blue": "#81A1C1",
    "brightBlue": "#81A1C1",
    "purple": "#B48EAD",
    "brightPurple": "#B48EAD",
    "cyan": "#88C0D0",
    "brightCyan": "#8FBCBB",
    "white": "#E5E9F0",
    "brightWhite": "#ECEFF4"
}
```

## Step-by-step

1. Open Windows Terminal → **Settings** (`Ctrl`+`,`) → **Open JSON file**.
2. Add the `"Nord"` scheme object into `"schemes": [ ... ]`.
3. Under `"profiles" → "list"`, find your Ubuntu/WSL profile and set:
   ```json
   "colorScheme": "Nord"
   ```
4. Optionally set a Nerd Font face for Starship/k9s glyphs:
   ```json
   "font": { "face": "<Nerd Font name>" }
   ```
5. Save — changes apply immediately without restarting the terminal.
