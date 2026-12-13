# CIEL

**C Interactive Environment Loop**: a REPL for C, written in Go.

Type C expressions, statements and functions at a prompt and see the result immediately. CIEL generates a C program behind the scenes, compiles it with your own compiler and runs it.

```text
ciel> int x = 5;
ciel> x++
=> 5
ciel> x * 2.5
=> 15
ciel> int twice(int n) { return n * 2; }
Function "twice" saved in ~/.ciel/functions.c
ciel> twice(x)
=> 12
ciel> :type x * 1.0
double (8 bytes)
```

## Features

- Expressions print their value without a `printf`.
- Variables stay alive for the whole session.
- Functions, `#define` directives and type definitions are saved between sessions.
- Multi-line input, history and Tab completion.
- Functions can be edited in your favorite editor, and redefined at any time.
- A time limit and an output limit protect you from runaway loops.
- The generated C code can be inspected (`:debug`) or exported (`:export`).

## Requirements

- Linux or another Unix-like system (tested on Linux)
- [Go](https://go.dev/dl/) 1.20 or later
- A C11 compiler: GCC, Clang or TCC (tested with GCC)
- `make` and `git`, to build with a version number

## Build

```sh
git clone https://github.com/jplozf/ciel ciel
cd ciel
make
./ciel
```

If the project has no `go.mod` yet, create it first:

```sh
go mod init ciel
go mod tidy
```

`make install` installs the binary with `go install`, and `make clean` removes the local one.

### Version number

The version has the form `N.n-abcdef`:

| Part     | Meaning                              | Source                        |
|----------|--------------------------------------|-------------------------------|
| `N`      | Major version                        | `majorVersion` in `main.go`   |
| `n`      | Number of git commits                | `git rev-list --count HEAD`   |
| `abcdef` | Short hash of the last commit        | first 6 characters of `HEAD`  |

Display it with `./ciel --version` (or `-v`), or with `:version` inside CIEL. A plain `go build` shows `0.0-unknown`. The commit count needs the full git history, so avoid shallow clones for release builds.

## Usage

Anything that does not start with `:` is treated as C code. Input continues on the next line (`...>`) while brackets or comments are still open.

### Commands

| Command                    | Description                                       |
|----------------------------|---------------------------------------------------|
| `:help`, `:h`              | Show the help                                     |
| `:list`, `:ls`             | List saved functions                              |
| `:show <name\|n\|all>`     | Show a function                                   |
| `:edit <name\|n>`          | Edit a function in `$VISUAL` or `$EDITOR`         |
| `:del <name\|n>`, `:rm`    | Delete a function                                 |
| `:globals`                 | List directives and type definitions              |
| `:delg <n>`                | Delete a directive or type definition             |
| `:session`                 | Show the statements of the current session        |
| `:undo`                    | Forget the last statement                         |
| `:reset`                   | Forget all session variables                      |
| `:type <expr>`             | Show the type and size of an expression           |
| `:lib [rm] <name>`         | List, add or remove linked libraries              |
| `:include [rm] <header>`   | List, add or remove headers                       |
| `:compiler <name>`         | Switch compiler                                   |
| `:timeout <seconds>`       | Set the maximum run time of your code             |
| `:export <file.c>`         | Write everything to a new C file                  |
| `:debug [code]`            | Toggle debug mode, or preview the generated code  |
| `:save`                    | Save functions and globals                        |
| `:clear`                   | Erase everything (`.bak` copies are kept)         |
| `:config`                  | Show the configuration                            |
| `:version`                 | Show the CIEL version                             |
| `:quit`, `:q`, `:exit`     | Leave CIEL                                        |

`Ctrl+C` cancels a multi-line input, and `Ctrl+D` leaves CIEL.

## Configuration

Everything is stored in `~/.ciel/`:

| File          | Content                          |
|---------------|----------------------------------|
| `config.json` | Compiler and build settings      |
| `functions.c` | Saved functions                  |
| `globals.c`   | Directives and type definitions  |
| `history`     | Input history                    |

The default `config.json` looks like this (`compiler` is `tcc` if it is installed, `gcc` otherwise):

```json
{
  "compiler": "gcc",
  "flags": ["-std=c11"],
  "libs": ["-lm"],
  "includes": ["stdio.h", "stdlib.h", "string.h", "math.h", "stdbool.h"],
  "timeout": 5
}
```

## How it works

For each input, CIEL builds a complete C file (headers, globals, functions and a `main`), compiles it in a temporary directory and runs it. To keep variables alive, `main` **replays the previous statements** before running the new one, and the replayed output is hidden.

## Limitations

- Side effects happen again on every replay, for example writing to a file. Values from `rand()` or `time()` may change. Use `:undo` or `:reset` if needed.
- Saved functions cannot see session variables.
- Session variables are lost when you quit.
- Programs cannot read from the keyboard (`scanf` gets no input).

> **Warning:** your code runs directly on your machine with your permissions. CIEL is not a sandbox.
