//go:build windows

package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// restrictPrivatePath writes real NTFS ACLs on Windows.
// Go's os.Chmod on Windows only toggles the read-only bit; bit patterns like 0600/0700
// have no effect. The initial password and background logs both rely on DACLs to keep
// other accounts on the same machine out.
func restrictPrivatePath(path string, _ os.FileMode) error {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return fmt.Errorf("打开进程令牌失败: %w", err)
	}
	defer token.Close()
	u, err := token.GetTokenUser()
	if err != nil || u == nil || u.User.Sid == nil {
		return fmt.Errorf("读取当前账户 SID 失败: %v", err)
	}
	sid := u.User.Sid.String()
	if sid == "" {
		return fmt.Errorf("当前账户 SID 为空")
	}
	// O: owner, D:PAI = Protected + Auto Inherit; only the current account gets full control.
	sddl := "O:" + sid + "D:PAI(A;OICI;FA;;;" + sid + ")"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("构造安全描述符失败: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("读取 owner 失败: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("读取 DACL 失败: %w", err)
	}
	return windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, dacl, nil,
	)
}
