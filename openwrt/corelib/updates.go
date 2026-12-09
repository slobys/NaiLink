// SPDX-License-Identifier: AGPL-3.0-only
package routercore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// An update receipt is published only after a verified managed download. Keep
// the original pinned distribution usable when there is no receipt.
type CoreReceipt struct {
	Engine     string `json:"engine"`
	Version    string `json:"version"`
	SHA256     string `json:"sha256"`
	MinAdapter int    `json:"min_adapter"`
	MaxAdapter int    `json:"max_adapter"`
}

var coreVersionPattern = regexp.MustCompile(`^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}(?:-nailink\.[0-9]{1,5})?$`)
var coreUpdateIDPattern = regexp.MustCompile(`^[a-f0-9]{24}$`)

func ValidCoreUpdateID(id string) bool { return coreUpdateIDPattern.MatchString(id) }

func CoreUpdateCandidate(binary, id string) string { return binary + ".candidate-" + id }

func coreBackupDir(binary, id string) string { return binary + ".rollback-" + id }

// Save a durable, private reference to the old executable and its receipt
// before the manager records a pending activation in state.json.
func BackupCoreBinary(binary, id string) error {
	if !ValidCoreUpdateID(id) {
		return errors.New("invalid_core_request")
	}
	if _, err := BinarySHA256(binary); err != nil {
		return err
	}
	receipt, err := Read(ReceiptPath(binary), 4096)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	dir := coreBackupDir(binary, id)
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err = os.Link(binary, filepath.Join(dir, "binary")); err == nil {
		err = Write(filepath.Join(dir, "receipt"), receipt)
	}
	if err != nil {
		FinishCoreBackup(binary, id, false)
		return err
	}
	parent, err := os.Open(filepath.Dir(dir))
	if err == nil {
		err = parent.Sync()
		parent.Close()
	}
	if err != nil {
		FinishCoreBackup(binary, id, false)
	}
	return err
}

// Keep the backup intact until the manager durably clears its pending state,
// so a restart during rollback can safely repeat this operation.
func RestoreCoreBinary(binary, id string) error {
	lock, err := LockBinary(binary, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	dir := coreBackupDir(binary, id)
	receipt, err := Read(filepath.Join(dir, "receipt"), 4096)
	if err != nil {
		return err
	}
	temp := filepath.Join(dir, "restore")
	if err = removeCoreUpdateFile(temp); err != nil {
		return err
	}
	if err = os.Link(filepath.Join(dir, "binary"), temp); err != nil {
		return err
	}
	if err = os.Rename(temp, binary); err != nil {
		return err
	}
	if len(receipt) != 0 {
		return Write(ReceiptPath(binary), receipt)
	}
	if err = removeCoreUpdateFile(ReceiptPath(binary)); err != nil {
		return err
	}
	parent, err := os.Open(filepath.Dir(binary))
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func removeCoreUpdateFile(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func FinishCoreBackup(binary, id string, keepPrevious bool) {
	dir := coreBackupDir(binary, id)
	old := filepath.Join(dir, "binary")
	if keepPrevious {
		_ = os.Rename(old, binary+".previous")
	}
	_ = os.Remove(old)
	_ = os.Remove(filepath.Join(dir, "receipt"))
	_ = os.Remove(filepath.Join(dir, "restore"))
	_ = os.Remove(dir)
}

func ValidCoreVersion(engine, version string) bool {
	return (engine == "sing-box" || engine == "mihomo") && coreVersionPattern.MatchString(version)
}
func ReceiptPath(binary string) string { return binary + ".version.json" }
func CoreBinaryIdentity(binary string) string {
	st, err := os.Lstat(binary)
	if err != nil {
		return "missing"
	}
	receipt, err := Read(ReceiptPath(binary), 4096)
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return "unknown"
	}
	return Fingerprint([]any{stat.Dev, stat.Ino, stat.Ctim, st.Size(), st.ModTime().UnixNano(), st.Mode(), string(receipt), err != nil})
}
func LockBinary(binary string, exclusive bool) (*os.File, error) {
	f, err := os.OpenFile(binary+".update.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		f.Close()
		return nil, errors.New("unsafe_core_lock")
	}
	operation := syscall.LOCK_SH
	if exclusive {
		operation = syscall.LOCK_EX
	}
	if err = syscall.Flock(int(f.Fd()), operation|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
func BinarySHA256(binary string) (string, error) {
	st, err := os.Lstat(binary)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() <= 0 || st.Size() > 200<<20 {
		return "", errors.New("unsafe_core_binary")
	}
	f, err := os.Open(binary)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, io.LimitReader(f, (200<<20)+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func ExpectedCoreVersion(binary, engine string) (string, error) {
	data, err := Read(ReceiptPath(binary), 4096)
	if os.IsNotExist(err) {
		if engine == "sing-box" {
			return SingBoxVersion, nil
		}
		if engine == "mihomo" {
			return MihomoVersion, nil
		}
	}
	if err != nil {
		return "", err
	}
	var receipt CoreReceipt
	if json.Unmarshal(data, &receipt) != nil || receipt.Engine != engine || !ValidCoreVersion(engine, receipt.Version) || !ValidRevision(receipt.SHA256) {
		return "", errors.New("invalid_core_receipt")
	}
	if receipt.MinAdapter < 1 || receipt.MaxAdapter < receipt.MinAdapter || AdapterRevision < receipt.MinAdapter || AdapterRevision > receipt.MaxAdapter {
		return "", errors.New("invalid_core_receipt")
	}
	digest, err := BinarySHA256(binary)
	if err != nil || digest != receipt.SHA256 {
		return "", errors.New("invalid_core_receipt")
	}
	return receipt.Version, nil
}
