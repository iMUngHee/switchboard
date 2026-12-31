package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"
)

// CreateSSH creates the first link only. Even a concurrent enrollment must
// never overwrite an existing configuration or redirect a running service.
func CreateSSH(path, pager, peer, remotePeer string, ssh SSH) error {
	doc := file{Version: Version, Pager: &pagerTable{Path: pager}, Link: map[string]linkTable{
		peer: {RemotePeer: remotePeer, SSH: &sshTable{Host: ssh.Host, Pager: ssh.Pager}},
	}}
	data, err := toml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode configuration: %w", err)
	}
	if _, err := Parse(data, path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}
