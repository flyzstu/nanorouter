//go:build unix

package router

import "golang.org/x/sys/unix"

// zcodeOSVersion 返回内核版本（对应参考客户端 node os.release() 的
// 语义：Unix 上是 uname -r，例如 7.1.13-200.fc44.x86_64）。uname 失败
// 时返回空串：该头只是指纹的一部分，缺失不致拒绝。
func zcodeOSVersion() string {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return ""
	}
	return unix.ByteSliceToString(uts.Release[:])
}
