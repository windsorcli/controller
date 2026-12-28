// Command registry-auth makes a password for the registry of the test cluster.
// It prints the Secrets with the password as YAML, writes a Docker
// configuration file for the programs on this host, and writes the containerd
// configuration with which the node of the cluster pulls images.
package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

const (
	user              = "windsor"
	registryNamespace = "registry"
	clusterHost       = "registry.registry.svc.cluster.local:5000"
)

type auth struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Auth     string `json:"auth"`
}

type dockerConfig struct {
	Auths map[string]auth `json:"auths"`
}

func main() {
	host := flag.String("host", "", "the address of the registry on this host, such as localhost:5000")
	dir := flag.String("docker-config", "", "the directory for config.json")
	node := flag.String("node-registry", "", "the URL of the registry from the node, such as http://node:30500")
	hosts := flag.String("hosts-file", "", "the hosts.toml of containerd to write, for the registry at --host")
	flag.Parse()
	if *host == "" || *dir == "" || *node == "" || *hosts == "" || flag.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "Usage: registry-auth --host <address> --docker-config <directory> --node-registry <url> --hosts-file <file>")
		os.Exit(2)
	}
	if err := run(*host, *dir, *node, *hosts, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "registry-auth:", err)
		os.Exit(1)
	}
}

func run(host, dir, node, hosts string, stdout io.Writer) error {
	password := rand.Text()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	config, err := json.Marshal(dockerConfig{Auths: map[string]auth{
		host:        newAuth(password),
		clusterHost: newAuth(password),
	}})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), config, 0o600); err != nil {
		return err
	}

	// The node has no name for host, so containerd sends the pull to node.
	toml := fmt.Sprintf("server = %q\n\n[host.%q.header]\n  Authorization = %q\n", node, node, "Basic "+newAuth(password).Auth)
	if err := os.WriteFile(hosts, []byte(toml), 0o600); err != nil {
		return err
	}

	for _, secret := range []corev1.Secret{
		newSecret(registryNamespace, "registry-htpasswd", corev1.SecretTypeOpaque, "htpasswd", user+":"+string(hash)+"\n"),
		newSecret(contract.DefaultNamespace, "registry", corev1.SecretTypeDockerConfigJson, corev1.DockerConfigJsonKey, string(config)),
	} {
		data, err := yaml.Marshal(secret)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(stdout, "---\n%s", data); err != nil {
			return err
		}
	}
	return nil
}

func newAuth(password string) auth {
	return auth{
		Username: user,
		Password: password,
		Auth:     base64.StdEncoding.EncodeToString([]byte(user + ":" + password)),
	}
}

func newSecret(namespace, name string, kind corev1.SecretType, key, value string) corev1.Secret {
	return corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       kind,
		StringData: map[string]string{key: value},
	}
}
