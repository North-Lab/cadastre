// Package bootstrap reads the bootstrap file: the settings a node needs before
// it can serve its API.
package bootstrap

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/password"
)

const encryptionKeySize = 32

type File struct {
	DataDir           string `toml:"data_dir"`
	EncryptionKeyFile string `toml:"encryption_key_file"`
	Node              struct {
		ID string `toml:"id"`
	} `toml:"node"`
	API struct {
		Listen          []string `toml:"listen"`
		CertificateFile string   `toml:"certificate_file"`
		PrivateKeyFile  string   `toml:"private_key_file"`
	} `toml:"api"`
	DNS struct {
		Listen []string `toml:"listen"`
	} `toml:"dns"`
	Metrics struct {
		Listen []string `toml:"listen"`
	} `toml:"metrics"`
	Cluster struct {
		// Address is empty for a node that others cannot reach.
		Address string `toml:"address"`
	} `toml:"cluster"`
	VirtualIP struct {
		// Interface is empty for a node that never holds a virtual IP.
		Interface string `toml:"interface"`
	} `toml:"virtual_ip"`
	Snapshots struct {
		// Directory is empty for a node that keeps no snapshots.
		Directory string `toml:"directory"`
	} `toml:"snapshots"`
	EmergencyAdmin struct {
		PasswordHashFile string `toml:"password_hash_file"`
	} `toml:"emergency_admin"`

	// EncryptionKey is what EncryptionKeyFile holds, decoded.
	EncryptionKey []byte `toml:"-"`
	// EmergencyAdminHash is the content of EmergencyAdmin.PasswordHashFile.
	EmergencyAdminHash string `toml:"-"`
}

// Load reads and checks the file at path. Its error names every setting at
// fault, and never quotes the content of a file that holds a secret.
func Load(path string) (*File, error) {
	var f File
	metadata, err := toml.DecodeFile(path, &f)
	if err != nil {
		return nil, fmt.Errorf("bootstrap file %s: %w", path, err)
	}

	var problems []error
	report := func(setting string, err error) {
		if err != nil {
			problems = append(problems, fmt.Errorf("bootstrap file %s: %s: %w", path, setting, err))
		}
	}
	for _, key := range metadata.Undecoded() {
		report(key.String(), errors.New("unknown setting"))
	}
	report("data_dir", checkPath(f.DataDir))
	report("node.id", checkNodeID(f.Node.ID))
	report("api.listen", checkListen(f.API.Listen))
	report("dns.listen", checkListen(f.DNS.Listen))
	if metadata.IsDefined("metrics") {
		report("metrics.listen", checkListen(f.Metrics.Listen))
	}
	report("cluster.address", checkClusterAddress(f.Cluster.Address))
	report("virtual_ip.interface", checkInterface(f.VirtualIP.Interface))
	if metadata.IsDefined("snapshots") {
		report("snapshots.directory", checkSnapshotDirectory(f.Snapshots.Directory, f.DataDir))
	}
	checkCertificate(f.API.CertificateFile, f.API.PrivateKeyFile, report)
	f.EncryptionKey, err = readEncryptionKey(f.EncryptionKeyFile)
	report("encryption_key_file", err)
	f.EmergencyAdminHash, err = readPasswordHash(f.EmergencyAdmin.PasswordHashFile)
	report("emergency_admin.password_hash_file", err)

	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	return &f, nil
}

// checkPath does not quote the path, which may be a secret put there by mistake.
func checkPath(path string) error {
	if path == "" {
		return errors.New("required")
	}
	if !filepath.IsAbs(path) {
		return errors.New("not an absolute path")
	}
	return nil
}

// checkSnapshotDirectory refuses one in the data directory, which must be emptied before
// a snapshot can be restored.
func checkSnapshotDirectory(directory, dataDir string) error {
	if err := checkPath(directory); err != nil {
		return err
	}
	if within, err := filepath.Rel(dataDir, directory); err == nil && filepath.IsLocal(within) {
		return errors.New("it must not be in data_dir, which has to be empty when a snapshot is restored")
	}
	return nil
}

func checkNodeID(id string) error {
	if id == "" {
		return errors.New("required")
	}
	return nodes.CheckID(id)
}

func checkListen(addresses []string) error {
	if len(addresses) == 0 {
		return errors.New("required")
	}
	for _, address := range addresses {
		if _, err := netip.ParseAddrPort(address); err != nil {
			return fmt.Errorf("%q is not an IP address and port, such as 192.0.2.1:8443 or [::]:8443", address)
		}
	}
	return nil
}

// checkClusterAddress refuses an address that means all of them, because the others
// are told to use it.
func checkClusterAddress(address string) error {
	if address == "" {
		return nil
	}
	parsed, err := netip.ParseAddrPort(address)
	if err != nil || parsed.Addr().IsUnspecified() || parsed.Addr().Zone() != "" {
		return fmt.Errorf("%q is not the IP address and port where other nodes reach this one, such as 192.0.2.1:8444", address)
	}
	return nil
}

var interfaceName = regexp.MustCompile(`^[^/\s]{1,15}$`)

// checkInterface does not look for the interface, which can come later.
func checkInterface(name string) error {
	if name != "" && !interfaceName.MatchString(name) {
		return fmt.Errorf("%q is not the name of a network interface, such as eth0", name)
	}
	return nil
}

func checkCertificate(certificateFile, privateKeyFile string, report func(setting string, err error)) {
	certificate, certificateErr := readFile(certificateFile)
	report("api.certificate_file", certificateErr)
	privateKey, privateKeyErr := readFile(privateKeyFile)
	report("api.private_key_file", privateKeyErr)
	if certificateErr != nil || privateKeyErr != nil {
		return
	}
	_, err := tls.X509KeyPair([]byte(certificate), []byte(privateKey))
	report("api.certificate_file and api.private_key_file", err)
}

func readEncryptionKey(path string) ([]byte, error) {
	content, err := readFile(path)
	if err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(content)
	if err != nil || len(key) != encryptionKeySize {
		return nil, fmt.Errorf("%s must hold %d random bytes in base64, as `openssl rand -base64 %d` prints", path, encryptionKeySize, encryptionKeySize)
	}
	return key, nil
}

func readPasswordHash(path string) (string, error) {
	hash, err := readFile(path)
	if err != nil {
		return "", err
	}
	if err := password.CheckHash(hash); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return hash, nil
}

func readFile(path string) (string, error) {
	if err := checkPath(path); err != nil {
		return "", err
	}
	content, err := os.ReadFile(path)
	var pathError *fs.PathError
	if errors.As(err, &pathError) {
		err = pathError.Err
	}
	return strings.TrimSpace(string(content)), err
}
