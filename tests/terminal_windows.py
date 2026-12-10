#!/usr/bin/env python3
"""Exercise the native Windows console using the OS pseudoconsole API."""
import ctypes as C
from ctypes import wintypes as W
import msvcrt
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading

kernel = C.WinDLL("kernel32", use_last_error=True)
pointer = C.c_void_p
size = C.c_size_t


class StartupInfo(C.Structure):
    _fields_ = [
        ("cb", W.DWORD), ("reserved", W.LPWSTR), ("desktop", W.LPWSTR),
        ("title", W.LPWSTR), ("x", W.DWORD), ("y", W.DWORD),
        ("width", W.DWORD), ("height", W.DWORD), ("columns", W.DWORD),
        ("rows", W.DWORD), ("fill", W.DWORD), ("flags", W.DWORD),
        ("show", W.WORD), ("reservedSize", W.WORD), ("reservedPtr", pointer),
        ("stdin", W.HANDLE), ("stdout", W.HANDLE), ("stderr", W.HANDLE),
    ]


class StartupEx(C.Structure):
    _fields_ = [("info", StartupInfo), ("attributes", pointer)]


class ProcessInfo(C.Structure):
    _fields_ = [("process", W.HANDLE), ("thread", W.HANDLE),
                ("pid", W.DWORD), ("tid", W.DWORD)]


def api(name, result, *arguments):
    fn = getattr(kernel, name)
    fn.restype, fn.argtypes = result, arguments
    return fn


create_console = api("CreatePseudoConsole", C.c_long, W.DWORD, W.HANDLE, W.HANDLE,
                     W.DWORD, C.POINTER(W.HANDLE))
close_console = api("ClosePseudoConsole", None, W.HANDLE)
init = api("InitializeProcThreadAttributeList", W.BOOL, pointer, W.DWORD, W.DWORD, C.POINTER(size))
update = api("UpdateProcThreadAttribute", W.BOOL, pointer, W.DWORD, size, pointer,
             size, pointer, pointer)
destroy = api("DeleteProcThreadAttributeList", None, pointer)
create = api("CreateProcessW", W.BOOL, W.LPCWSTR, W.LPWSTR, pointer, pointer, W.BOOL,
             W.DWORD, pointer, W.LPCWSTR, C.POINTER(StartupEx), C.POINTER(ProcessInfo))
wait = api("WaitForSingleObject", W.DWORD, W.HANDLE, W.DWORD)
exit_code = api("GetExitCodeProcess", W.BOOL, W.HANDLE, C.POINTER(W.DWORD))
terminate = api("TerminateProcess", W.BOOL, W.HANDLE, W.UINT)
close = api("CloseHandle", W.BOOL, W.HANDLE)
vt = re.compile(rb"\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07]*(?:\x07|\x1b\\)")


def check(ok):
    if not ok:
        raise C.WinError(C.get_last_error())


def exercise(binary, end):
    rd, writer = os.pipe()
    reader, wr = os.pipe()
    pc, pi = W.HANDLE(), ProcessInfo()
    count = size()
    init(None, 1, 0, C.byref(count))
    buf = C.create_string_buffer(count.value)
    output = bytearray()
    changed = threading.Condition()

    def drain():
        with os.fdopen(reader, "rb", buffering=0) as src:
            while chunk := src.read(8192):
                with changed:
                    output.extend(chunk)
                    changed.notify_all()

    def until(needle):
        with changed:
            if not changed.wait_for(lambda: needle in vt.sub(b"", output), timeout=12):
                raise AssertionError((needle, bytes(output[-1024:])))

    try:
        hr = create_console((30 << 16) | 100, msvcrt.get_osfhandle(rd),
                            msvcrt.get_osfhandle(wr), 0, C.byref(pc))
        if hr:
            raise OSError("CreatePseudoConsole", hex(hr & 0xffffffff))
        check(init(buf, 1, 0, C.byref(count)))
        check(update(buf, 0, 0x00020016, pc, C.sizeof(pc), None, None))
        startup = StartupEx()
        startup.info.cb = C.sizeof(startup)
        startup.attributes = C.cast(buf, pointer)
        cmd = C.create_unicode_buffer(subprocess.list2cmdline([binary, "--profile", "lab", "shell"]))
        thread = threading.Thread(target=drain, daemon=True)
        thread.start()
        check(create(binary, cmd, None, None, False, 0x00080000, None, None,
                     C.byref(startup), C.byref(pi)))
        until(b"lab:/home/alice>")
        os.write(writer, b"cd /ho\t\r")
        until(b"lab:/home>")
        os.write(writer, end)
        if wait(pi.process, 12000) != 0:
            raise AssertionError(("shell did not exit", bytes(output[-1024:])))
        rc = W.DWORD()
        check(exit_code(pi.process, C.byref(rc)))
        assert rc.value == 0, (rc.value, bytes(output[-1024:]))
    finally:
        if pi.process:
            if wait(pi.process, 0) != 0:
                terminate(pi.process, 1)
            close(pi.thread)
            close(pi.process)
        os.close(writer)
        if pc:
            close_console(pc)
        os.close(wr)
        os.close(rd)
        destroy(buf)


if __name__ == "__main__":
    binary = str(Path(sys.argv[1]).resolve())
    with tempfile.TemporaryDirectory() as work:
        os.environ.update(XDG_CONFIG_HOME=work, XDG_STATE_HOME=work)
        csv = Path(work, "test.csv")
        csv.write_text("Access Key Id,Secret Access Key\nexample,example\n")
        subprocess.run([binary, "config", "bind", "demo", "--credentials-file", csv], check=True)
        subprocess.run([binary, "config", "add", "lab", "--region", "cn-east-4", "--root",
                        "obs://example/work/", "--home", "alice", "--credential", "demo"], check=True)
        for end in (b"exit\r", b"quit\r", b"\x04"):
            exercise(binary, end)
    print("Native ConPTY Tab, exit, quit and Ctrl+D passed.")
