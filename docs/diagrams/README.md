# README diagrams

The README uses three looping GIFs in light and dark themes. Open [ato-animated.html](ato-animated.html) in a browser to view the original interactive diagrams and switch between tabs.

To rebuild the GIFs, install FFmpeg and run these commands from this directory. Set `CHROME_BIN` or `FFMPEG` to select a specific executable. The renderer captures the full 2.4-second arrow cycle at 20 frames per second.

```sh
npm ci
npx playwright-core install chromium
node render-animations.mjs
```

## Earlier static diagrams

Edit the node text, positions and edges in [diagrams.jsx](src/diagrams.jsx). The cards and edge labels share [styles.css](src/styles.css).

From this directory, install the pinned dependencies and export all three PNGs to `docs/assets/`:

```sh
npm ci
npx playwright-core install chromium
npm run render
```

To use an existing Chromium installation, set `CHROME_BIN` to its executable path. To compare an export before replacing the checked-in images, pass an output directory with `npm run render -- /path/to/output`. The original PNGs used Chromium build 1254 on Apple Silicon macOS. System fonts and Chromium versions can affect pixel-level comparisons.

For a live preview, run `npm run dev` and open the URL printed by Vite. Use `?diagram=architecture`, `?diagram=lifecycle` or `?diagram=dag-cluster` to select the diagram.
