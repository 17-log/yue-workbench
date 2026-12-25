package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
)

const userBindingFile = "binding.json"

var (
	errAlreadyBound   = errors.New("DEVICE_ALREADY_BOUND: 当前系统用户已有设备绑定，请先在原部署器解除绑定")
	errBindingInvalid = errors.New("DEVICE_BINDING_INVALID: 无法核对当前系统用户的绑定记录，请联系企业 IT")
)

// Keep enrollment identity in the native default state directory, separate
// from workspace state and the OS keyring. It can recover an interrupted bind
// or withdraw the enrollment when the workspace state file is lost.
type userBinding struct {
	Directory  string `json:"directory"`
	Device     string `json:"device"`
	Enrollment State  `json:"enrollment"`
}

func newUserBinding(dir string, s State) userBinding {
	return userBinding{Directory: dir, Device: s.Device, Enrollment: State{
		Portal: s.Portal, Device: s.Device, Tenant: s.Tenant, Member: s.Member, PublicKey: s.PublicKey,
		TrustRoot: s.TrustRoot, AllowHTTP: s.AllowHTTP, SelfHosted: s.SelfHosted,
		TrustSequence: s.TrustSequence, TrustDigest: s.TrustDigest, DeviceExpiry: s.DeviceExpiry,
		RevocationConfirmed: s.RevocationConfirmed,
	}}
}

func lockUserBinding() (*flock.Flock, string, error) {
	root, _, err := stateDirectory("")
	if err != nil {
		return nil, "", err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return nil, "", err
	}
	gate := flock.New(filepath.Join(root, "binding.lock"))
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	ok, err := gate.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil || !ok {
		_ = gate.Close()
		return nil, "", errors.New("DEVICE_BINDING_BUSY: 当前系统用户正在绑定或解绑，请稍后重试")
	}
	return gate, filepath.Join(root, userBindingFile), nil
}

func sameStateDirectory(a, b string) bool {
	if a == b {
		return true
	}
	left, leftErr := os.Stat(a)
	right, rightErr := os.Stat(b)
	return leftErr == nil && rightErr == nil && os.SameFile(left, right)
}

func bindingID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func readUserBinding(file string) (userBinding, error) {
	var binding userBinding
	err := readJSON(file, &binding)
	if err == nil {
		if !bindingID(binding.Device) || !filepath.IsAbs(binding.Directory) || binding.Enrollment.Device != binding.Device {
			return userBinding{}, errBindingInvalid
		}
		var state State
		if stateErr := readJSON(filepath.Join(binding.Directory, "device.json"), &state); stateErr == nil && state.Device == "" && state.ReleasedDevice == binding.Device {
			if err = os.Remove(file); err != nil {
				return userBinding{}, err
			}
			syncDirectory(filepath.Dir(file))
		} else {
			return binding, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return userBinding{}, errBindingInvalid
	}
	// Import the default binding before allowing a fresh alternate directory.
	var defaultState State
	root := filepath.Dir(file)
	if err = readJSON(filepath.Join(root, "device.json"), &defaultState); err != nil && !errors.Is(err, os.ErrNotExist) {
		return userBinding{}, errBindingInvalid
	}
	if defaultState.Device != "" {
		if !bindingID(defaultState.Device) {
			return userBinding{}, errBindingInvalid
		}
		binding = newUserBinding(root, defaultState)
		return binding, writeJSON(file, binding)
	}
	return userBinding{}, nil
}

func (a *Agent) RequireCurrentBinding() error {
	if !bindingID(a.State.Device) || a.State.RevocationConfirmed {
		return errors.New("DEVICE_NOT_BOUND: 请完成现有设备的解绑或重新连接工作台")
	}
	gate, path, err := lockUserBinding()
	if err != nil {
		return err
	}
	defer gate.Close()
	binding, err := readUserBinding(path)
	if err != nil {
		return err
	}
	if binding.Device == "" {
		return writeJSON(path, newUserBinding(a.Dir, a.State))
	}
	if binding.Device != a.State.Device || !sameStateDirectory(a.Dir, binding.Directory) {
		return errAlreadyBound
	}
	if binding.Enrollment.RevocationConfirmed {
		return errors.New("DEVICE_NOT_BOUND: 请完成现有设备的解绑或重新连接工作台")
	}
	return nil
}

func (a *Agent) recoverUserBinding() error {
	if a.State.Device != "" {
		return nil
	}
	root, _, err := stateDirectory("")
	if err != nil {
		return err
	}
	var saved userBinding
	if err = readJSON(filepath.Join(root, userBindingFile), &saved); err != nil || !sameStateDirectory(a.Dir, saved.Directory) {
		return nil
	}
	gate, path, err := lockUserBinding()
	if err != nil {
		return err
	}
	defer gate.Close()
	binding, err := readUserBinding(path)
	if err != nil || binding.Device == "" || !sameStateDirectory(a.Dir, binding.Directory) {
		return err
	}
	a.State = binding.Enrollment
	return a.save()
}

func (a *Agent) Unlink(ctx context.Context) error { return a.unlink(ctx, true) }

func (a *Agent) unlink(ctx context.Context, restoreDesktop bool) error {
	device := a.State.Device
	if device == "" {
		return nil
	}
	if !bindingID(device) || !bindingID(a.State.Tenant) {
		return errBindingInvalid
	}
	gate, path, err := lockUserBinding()
	if err != nil {
		return err
	}
	defer gate.Close()
	binding, err := readUserBinding(path)
	if err != nil {
		return err
	}
	if binding.Device == "" {
		binding = newUserBinding(a.Dir, a.State)
		if err = writeJSON(path, binding); err != nil {
			return err
		}
	}
	ownsBinding := binding.Device == device && sameStateDirectory(a.Dir, binding.Directory)
	if !a.State.RevocationConfirmed {
		if !ownsBinding || !binding.Enrollment.RevocationConfirmed {
			if err = a.requestWithdrawal(ctx); err != nil {
				return err
			}
		}
		a.State.RevocationConfirmed = true
		if err = a.save(); err != nil {
			a.State.RevocationConfirmed = false
			return err
		}
	}
	if ownsBinding && !binding.Enrollment.RevocationConfirmed {
		binding.Enrollment.RevocationConfirmed = true
		if err = writeJSON(path, binding); err != nil {
			return err
		}
	}
	if restoreDesktop {
		restored, err := a.RestoreDesktop(ctx, "", true)
		switch {
		case errors.Is(err, errDesktopConflict), errors.Is(err, errDesktopJournal), errors.Is(err, errDesktopUnreadable):
			fmt.Fprintln(a.Output, "保留了需要核对的桌面配置。应用新企业的 Codex 桌面配置前，请由配置负责人审核。")
		case err != nil:
			return err
		case restored:
			fmt.Fprintln(a.Output, "已移除原企业写入的桌面设置，请重新打开 Codex 桌面。")
		}
	}
	for _, kind := range []string{"model", "device"} {
		if err := a.deleteToken(device, kind); err != nil {
			return err
		}
	}
	previous := a.State
	a.State = State{Portal: previous.Portal, ReleasedDevice: device}
	if err = a.save(); err != nil {
		a.State = previous
		return err
	}
	if ownsBinding {
		_, err = readUserBinding(path)
	}
	return err
}

func (a *Agent) requestWithdrawal(ctx context.Context) error {
	portal, err := allowedURLWithHTTP(a.State.Portal, false, a.State.AllowHTTP)
	if err != nil || portal != a.State.Portal {
		return errBindingInvalid
	}
	token, err := a.loadToken(a.State.Device, "device")
	if err != nil {
		return errors.New("DEVICE_UNLINK_CREDENTIAL_REQUIRED: 无法读取旧设备凭证，请联系企业 IT 核对原绑定")
	}
	status, err := a.call(ctx, "POST", a.devicePath()+"/unlink", token, nil, nil)
	if err != nil || status != http.StatusNoContent {
		return errors.New("DEVICE_UNLINK_UNCONFIRMED: 未取得原工作台的撤销回执，请恢复连接后重试")
	}
	return nil
}
