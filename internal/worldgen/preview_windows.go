package worldgen

import (
	"os"
	"syscall"
)

const previewOpenFlags = 0

func singlePreviewFile(file *os.File, _ os.FileInfo) bool {
	var stat syscall.ByHandleFileInformation
	return syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &stat) == nil && stat.NumberOfLinks == 1
}
