// Package cli is the persofile command line, shared by cmd/persofile and
// tools that add converters for further formats.
//
// persofile checks SIM personalisation output files (vendor OUT
// files, CSV card data, key files) and hands their cards to provisioning
// tools.
//
//	persofile check  [flags] FILE   dry-run report; exit 0 clean, 1 errors, 2 usage
//	persofile export [flags] FILE   report and cards with keys in clear, as JSON, to a pipe only
//	persofile template              the generic key file (CSV) with one synthetic card
//	persofile aliases               the built-in variable names per field
//
// Secrets never go on the command line (other users can read it). The
// transport key and the operator OP come from files, the environment, or
// standard input:
//
//	-tk-file F      transport keys, one per line: key=<hex> alg=aes|3des|des [mode=ecb|cbc]
//	                [iv=zero|pysim|<hex>] [pad=none|m2] [fields=...] [kcv=<hex>] [id=<n>]
//	-op-file F      the OP in hex, optionally followed by kcv=<hex>
//	PERSOFILE_TK, PERSOFILE_OP   the same, in the environment (several keys separated by ';')
//	-secrets-stdin  lines "tk: <spec>" and "op: <hex> [kcv=<hex>]" on standard input
package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"ota-platform/pkg/persofile"
)

// Converter turns another file format into a file the parser reads (an
// OUT or CSV text, typically the generic key file). Tools that support
// formats this package does not (vendor-specific ones) pass converters to
// Run; Detect sees the raw file.
type Converter interface {
	Name() string
	Detect(data []byte) bool
	Convert(data []byte) (string, error)
}

func usage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `usage: persofile check|export [flags] FILE
       persofile template | aliases
flags:
  -mapping F       variable name mapping (NAME = field per line)
  -tk-file F       transport key(s), one per line (or env PERSOFILE_TK)
  -op-file F       operator OP for OPc (or env PERSOFILE_OP)
  -secrets-stdin   read "tk: ..." and "op: ..." lines from standard input
  -luhn-warn       ICCID check digit mismatches are warnings
  -plmn 00101      every IMSI must start with this MCC+MNC
  -json            (check) print the report as JSON
  -sample N        (check) list the first N cards, masked (default 5)`)
}

// Run is the persofile command line: check, export, template, aliases.
// It returns the exit code.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, converters ...Converter) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "template":
		_, _ = io.WriteString(stdout, persofile.KeyFileTemplate())
		return 0
	case "aliases":
		a := persofile.Aliases()
		var fields []string
		for f := range a {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		for _, f := range fields {
			sort.Strings(a[f])
			_, _ = fmt.Fprintf(stdout, "%-12s %s\n", f, strings.Join(a[f], ", "))
		}
		return 0
	case "check", "export":
	case "-h", "--help", "help":
		usage(stdout)
		return 0
	default:
		usage(stderr)
		return 2
	}
	cmd := args[0]
	fs := flag.NewFlagSet("persofile "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	mapping := fs.String("mapping", "", "")
	tkFile := fs.String("tk-file", "", "")
	opFile := fs.String("op-file", "", "")
	secStdin := fs.Bool("secrets-stdin", false, "")
	luhnWarn := fs.Bool("luhn-warn", false, "")
	plmn := fs.String("plmn", "", "")
	asJSON := fs.Bool("json", false, "")
	sample := fs.Int("sample", 5, "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
		usage(stderr)
		return 2
	}
	opts := persofile.Options{LuhnWarnOnly: *luhnWarn, PLMN: *plmn}
	defer func() {
		for _, tk := range opts.TransportKeys {
			tk.Wipe()
		}
		opts.OP.Wipe()
	}()
	if *mapping != "" {
		mf, err := os.Open(*mapping)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "persofile:", err)
			return 2
		}
		opts.Mapping, err = persofile.ParseMapping(mf)
		_ = mf.Close()
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "persofile:", err)
			return 2
		}
	}
	if err := loadSecrets(&opts, *tkFile, *opFile, *secStdin, stdin, stderr); err != nil {
		_, _ = fmt.Fprintln(stderr, "persofile:", err)
		return 2
	}
	data, err := readLimited(fs.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "persofile:", err)
		return 2
	}
	for _, c := range converters {
		if c.Detect(data) {
			text, err := c.Convert(data)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "persofile: %s: %v\n", c.Name(), err)
				return 1
			}
			_, _ = fmt.Fprintf(stderr, "persofile: read as %s\n", c.Name())
			data = []byte(text)
			break
		}
	}
	f, err := persofile.Parse(bytes.NewReader(data), opts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "persofile:", err)
		return 1
	}
	defer f.Wipe()
	if cmd == "export" {
		if isTerminal(stdout) {
			_, _ = fmt.Fprintln(stderr, "persofile: export writes keys in clear; pipe it into the provisioning tool, not a terminal")
			return 2
		}
		if err := f.WriteExport(stdout); err != nil {
			_, _ = fmt.Fprintln(stderr, "persofile:", err)
			return 1
		}
	} else {
		rep := f.Report(*sample)
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(rep)
		} else {
			for _, tk := range opts.TransportKeys {
				_, _ = fmt.Fprintf(stdout, "transport key: %s\n", tk.Describe())
			}
			if len(opts.OP) > 0 {
				_, _ = fmt.Fprintf(stdout, "OP: %s\n", opts.OP.Masked())
			}
			rep.WriteText(stdout)
		}
	}
	if !f.OK() {
		return 1
	}
	return 0
}

// loadSecrets reads the transport keys and the OP from files, the
// environment and standard input. Error messages never contain them.
func loadSecrets(opts *persofile.Options, tkFile, opFile string, fromStdin bool, stdin io.Reader, stderr io.Writer) error {
	var tkLines, opLines []string
	readFile := func(p string) (string, error) {
		st, err := os.Stat(p)
		if err != nil {
			return "", err
		}
		if st.Mode().Perm()&0o077 != 0 {
			_, _ = fmt.Fprintf(stderr, "persofile: warning: %s is readable by other users (chmod 600)\n", p)
		}
		b, err := os.ReadFile(p)
		return string(b), err
	}
	if tkFile != "" {
		s, err := readFile(tkFile)
		if err != nil {
			return err
		}
		tkLines = append(tkLines, strings.Split(s, "\n")...)
	} else if v := os.Getenv("PERSOFILE_TK"); v != "" {
		tkLines = append(tkLines, strings.Split(strings.ReplaceAll(v, "\n", ";"), ";")...)
	}
	if opFile != "" {
		s, err := readFile(opFile)
		if err != nil {
			return err
		}
		opLines = append(opLines, s)
	} else if v := os.Getenv("PERSOFILE_OP"); v != "" {
		opLines = append(opLines, v)
	}
	if fromStdin {
		sc := bufio.NewScanner(io.LimitReader(stdin, 64<<10))
		for sc.Scan() {
			l := strings.TrimSpace(sc.Text())
			switch {
			case l == "" || strings.HasPrefix(l, "#"):
			case strings.HasPrefix(l, "tk:"):
				tkLines = append(tkLines, strings.TrimPrefix(l, "tk:"))
			case strings.HasPrefix(l, "op:"):
				opLines = append(opLines, strings.TrimPrefix(l, "op:"))
			default:
				return errors.New("standard input: want lines that start with tk or op")
			}
		}
	}
	keys, err := persofile.ParseTransportKeys(strings.NewReader(strings.Join(tkLines, "\n")))
	if err != nil {
		return err
	}
	opts.TransportKeys = keys
	var ops []string
	for _, l := range opLines {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			ops = append(ops, l)
		}
	}
	switch len(ops) {
	case 0:
		return nil
	case 1:
	default:
		return errors.New("more than one OP given")
	}
	op, err := persofile.ParseOP(ops[0])
	if err != nil {
		return err
	}
	opts.OP = op
	return nil
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// readLimited reads a file of at most persofile.MaxFileSize bytes.
func readLimited(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, persofile.MaxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > persofile.MaxFileSize {
		return nil, fmt.Errorf("%s: larger than %d bytes", p, persofile.MaxFileSize)
	}
	return b, nil
}
