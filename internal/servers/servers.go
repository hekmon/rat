package servers

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/hekmon/rat/internal/flags"
	"github.com/hekmon/rat/tmux/names"

	"github.com/BurntSushi/toml"
)

// Errors of Read, each wrapped with the path of the file and why.
var (
	// ErrRead is returned for a file that can not be read.
	ErrRead = errors.New("can not read the servers file")
	// ErrSyntax is returned for a file the TOML library refuses.
	ErrSyntax = errors.New("invalid TOML in the servers file")
	// ErrContent is returned for a file the TOML library decodes, but that does not name servers as
	// expected.
	ErrContent = errors.New("invalid servers file")
)

// Keys of the file.
const (
	serversKey = "servers"
	addressKey = "address"
	bundleKey  = "bundle"
)

// Server is a server the file names.
type Server struct {
	// Name is its name in the file, a plain name.
	Name string
	// Address is the address of its ratd, HOST:PORT, as written.
	Address string
	// Bundle is its client directory: as written when absolute, otherwise joined to the directory
	// of the file.
	Bundle string
}

// Read reads the servers the file at path names, in name order (bytewise). For a file not naming
// them as the package documentation describes, it returns no server and an error wrapping
// ErrRead, ErrSyntax or ErrContent, which holds path as given: for ErrSyntax, the line the TOML
// library reports, and for ErrContent, the name of the server at fault and its key, the first
// fault in name order. The bundles are not looked at: a directory missing is not an error here.
func Read(path string) ([]Server, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w %s: %w", ErrRead, path, err)
	}
	// into maps, which keep every key as spelled: decoding into a struct would match keys whatever
	// their case
	var file map[string]any
	if _, err = toml.Decode(string(data), &file); err != nil {
		return nil, fmt.Errorf("%w %s: %w", ErrSyntax, path, err)
	}
	list, err := read(path, file)
	if err != nil {
		return nil, fmt.Errorf("%w %s: %w", ErrContent, path, err)
	}
	return list, nil
}

// read returns the servers of the decoded file, or its first fault.
func read(path string, file map[string]any) ([]Server, error) {
	for _, key := range slices.Sorted(maps.Keys(file)) {
		if key != serversKey {
			return nil, fmt.Errorf("unexpected top-level key %q, only %q is expected", key, serversKey)
		}
	}
	value, ok := file[serversKey]
	if !ok {
		return nil, fmt.Errorf("no %q table", serversKey)
	}
	table, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%q is not a table of servers ([%s.NAME])", serversKey, serversKey)
	}
	if len(table) == 0 {
		return nil, fmt.Errorf("no server in %q", serversKey)
	}
	list := make([]Server, 0, len(table))
	for _, name := range slices.Sorted(maps.Keys(table)) {
		server, err := readServer(path, name, table[name])
		if err != nil {
			return nil, fmt.Errorf("server %q: %w", name, err)
		}
		list = append(list, server)
	}
	return list, nil
}

// readServer returns the server name of the file at path, from its decoded value, or its first
// fault: its name, its value not being a table, its keys other than address and bundle in byte
// order, then address and bundle.
func readServer(path, name string, value any) (Server, error) {
	if err := names.Check(name); err != nil {
		return Server{}, err
	}
	table, ok := value.(map[string]any)
	if !ok {
		return Server{}, fmt.Errorf("not a table, expected %q and %q", addressKey, bundleKey)
	}
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if key != addressKey && key != bundleKey {
			return Server{}, fmt.Errorf("unexpected key %q, only %q and %q are expected, in lower case", key,
				addressKey, bundleKey)
		}
	}
	address, err := stringKey(table, addressKey)
	if err != nil {
		return Server{}, err
	}
	if err = flags.CheckAddress(address); err != nil {
		return Server{}, fmt.Errorf("key %q: %w", addressKey, err)
	}
	bundle, err := stringKey(table, bundleKey)
	if err != nil {
		return Server{}, err
	}
	if bundle == "" {
		return Server{}, fmt.Errorf("key %q: empty", bundleKey)
	}
	if !filepath.IsAbs(bundle) {
		bundle = filepath.Join(filepath.Dir(path), bundle)
	}
	return Server{Name: name, Address: address, Bundle: bundle}, nil
}

// stringKey returns the string at key of table, or why there is none.
func stringKey(table map[string]any, key string) (string, error) {
	value, ok := table[key]
	if !ok {
		return "", fmt.Errorf("key %q missing", key)
	}
	s, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("key %q: not a string", key)
	}
	return s, nil
}
