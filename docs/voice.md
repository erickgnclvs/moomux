# Voice input

The chat view's mic button turns speech into text in the message box, on the
computer running moomux: you edit it and send it as an ordinary message, and
no audio goes to the agent. It needs whisper.cpp's `whisper-cli`, ffmpeg and
a speech model on that computer. If anything is missing, the mic says what,
and how to install it there.

Install the two programs for your system below, then get the model:

```bash
moomux voice setup
```

It downloads the model (about 466 MB, English only) to
`~/.local/share/moomux/models/ggml-small.en.bin`, the exact path moomux looks
at, and checks for the other two. To download it yourself instead, save
https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.en.bin
at that path. A 30-second clip takes about 2.5 seconds on an M4.

## macOS

```bash
brew install whisper.cpp ffmpeg
```

## Linux

On Ubuntu 26.04 or later:

```bash
sudo apt install whisper.cpp ffmpeg
```

On older Ubuntu, install ffmpeg with apt and build `whisper-cli`:

```bash
sudo apt install build-essential cmake git ffmpeg
git clone --depth 1 https://github.com/ggml-org/whisper.cpp
cd whisper.cpp
cmake -B build -DBUILD_SHARED_LIBS=OFF
cmake --build build -j --config Release
sudo install build/bin/whisper-cli /usr/local/bin/
```

If you installed moomux with Homebrew, `brew install whisper.cpp ffmpeg` works
on any version. The `.deb`'s background core only looks in `/usr/local/bin`
and `/usr/bin`, so with it, use apt or the build above.

## Windows

moomux runs inside WSL2, so voice input does too: run the Linux steps in your
Ubuntu terminal, not in PowerShell. moomux can't use programs installed in
Windows (with winget, say), and the model goes in your Ubuntu home folder,
not your Windows one. `lsb_release -r` shows which Ubuntu you have.
