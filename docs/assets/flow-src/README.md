# flow.png source

`flow.html` lays out `../flow.png`; the stickers in `chars/` are generated illustrations.
To rebuild after editing the HTML (macOS, Google Chrome):

```sh
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" --headless=new --hide-scrollbars \
  --default-background-color=00000000 --window-size=1600,1040 \
  --screenshot="$PWD/../flow.png" "file://$PWD/flow.html"
```

Run it from this directory. Keep the labels in step with "How a run goes" in the top-level README.
