#pragma once

#if defined(__wasi__)
#error "cpx/project requires a native host"
#endif

#include <cstdlib>
#include <filesystem>
#include <fstream>
#include <string>
#include <vector>
#ifdef _WIN32
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#include <random>
#else
#include <cerrno>
#include <fcntl.h>
#include <sys/wait.h>
#include <unistd.h>
#endif

namespace cpx::project::detail {
namespace files = std::filesystem;

inline std::string utf8(const files::path& path) {
    auto s = path.u8string();
    return {reinterpret_cast<const char*>(s.data()), s.size()};
}

class temporary {
    files::path path_;
public:
    temporary() {
        std::error_code ec;
        auto root = files::temp_directory_path(ec);
        if (ec) return;
#ifdef _WIN32
        std::random_device random;
        for (int attempt = 0; attempt < 32; ++attempt) {
            auto candidate = root / ("cpx-" + std::to_string(random()) + "-" + std::to_string(random()));
            if (CreateDirectoryW(candidate.c_str(), nullptr)) {
                path_ = std::move(candidate);
                break;
            }
            if (GetLastError() != ERROR_ALREADY_EXISTS) break;
        }
#else
        auto name = (root / "cpx-XXXXXX").string();
        if (mkdtemp(name.data())) path_ = name;
#endif
    }
    temporary(const temporary&) = delete;
    temporary& operator=(const temporary&) = delete;
    ~temporary() {
        std::error_code ec;
        if (!path_.empty()) files::remove_all(path_, ec);
    }
    const files::path& path() const { return path_; }
};

inline files::path executable(const std::string& explicit_path) {
    std::error_code ec;
    if (explicit_path.find('\0') != explicit_path.npos) return {};
    if (!explicit_path.empty()) return files::absolute(files::u8path(explicit_path), ec);
#ifdef _WIN32
    if (auto p = _wgetenv(L"CPX_EXECUTABLE"); p && *p) return files::absolute(p, ec);
    const wchar_t* path = _wgetenv(L"PATH");
    wchar_t found[32768];
    if (!path || !*path) return {};
    auto n = SearchPathW(path, L"cpx.exe", nullptr, 32768, found, nullptr);
    if (n && n < 32768) return found;
#else
    if (auto p = std::getenv("CPX_EXECUTABLE"); p && *p) return files::absolute(p, ec);
    if (auto path = std::getenv("PATH")) {
        std::string dirs(path);
        for (size_t i = 0; i < dirs.size();) {
            auto end = dirs.find(':', i);
            if (i != end) {
                auto p = files::path(dirs.substr(i, end - i)) / "cpx";
                if (access(p.c_str(), X_OK) == 0) return files::absolute(p, ec);
            }
            if (end == dirs.npos) break;
            i = end + 1;
        }
    }
#endif
    return {};
}

#ifdef _WIN32
// Quote one argv element for the Windows command line. No command interpreter
// participates, including when a value contains quotes or shell metacharacters.
inline std::wstring quoted_argument(const std::wstring& arg) {
    std::wstring result(1, L'"');
    size_t slashes = 0;
    for (auto c : arg) {
        if (c == L'\\') { ++slashes; continue; }
        result.append(c == L'"' ? 2 * slashes + 1 : slashes, L'\\');
        result += c;
        slashes = 0;
    }
    result.append(2 * slashes, L'\\');
    return result + L'"';
}

inline int spawn(const files::path& program, const std::vector<std::string>& args,
                 const files::path& cwd, const files::path& streams) {
    std::wstring line = quoted_argument(program.wstring());
    for (auto& arg : args) {
        int width = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, arg.c_str(), -1, nullptr, 0);
        if (width <= 0) return -1;
        std::wstring verb(width, L'\0');
        MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, arg.c_str(), -1, verb.data(), width);
        verb.pop_back();
        line += L" " + quoted_argument(verb);
    }
    SECURITY_ATTRIBUTES security{sizeof(SECURITY_ATTRIBUTES), nullptr, TRUE};
    struct handles {
        HANDLE h[3]{};
        ~handles() { for (auto f : h) if (f && f != INVALID_HANDLE_VALUE) CloseHandle(f); }
    } io;
    int i = 0;
    for (auto name : {"stdin", "stdout", "stderr"}) {
        auto f = CreateFileW((streams / name).c_str(), i ? GENERIC_WRITE : GENERIC_READ,
                             FILE_SHARE_READ, &security, i ? CREATE_NEW : OPEN_EXISTING, 0, nullptr);
        if (f == INVALID_HANDLE_VALUE) return -1;
        io.h[i++] = f;
    }
    SIZE_T size = 0;
    InitializeProcThreadAttributeList(nullptr, 1, 0, &size);
    std::vector<unsigned char> storage(size);
    STARTUPINFOEXW start{};
    start.StartupInfo.cb = sizeof(start);
    start.StartupInfo.dwFlags = STARTF_USESTDHANDLES;
    start.StartupInfo.hStdInput = io.h[0];
    start.StartupInfo.hStdOutput = io.h[1];
    start.StartupInfo.hStdError = io.h[2];
    start.lpAttributeList = reinterpret_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(storage.data());
    if (!InitializeProcThreadAttributeList(start.lpAttributeList, 1, 0, &size)) return -1;
    PROCESS_INFORMATION proc{};
    bool ok = UpdateProcThreadAttribute(start.lpAttributeList, 0, PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
                                        io.h, sizeof(io.h), nullptr, nullptr) &&
              CreateProcessW(program.c_str(), line.data(), nullptr, nullptr, TRUE,
                             EXTENDED_STARTUPINFO_PRESENT | CREATE_NO_WINDOW, nullptr,
                             cwd.empty() ? nullptr : cwd.c_str(), &start.StartupInfo, &proc);
    DeleteProcThreadAttributeList(start.lpAttributeList);
    if (!ok) return -1;
    CloseHandle(proc.hThread);
    DWORD status = 0;
    ok = WaitForSingleObject(proc.hProcess, INFINITE) == WAIT_OBJECT_0 && GetExitCodeProcess(proc.hProcess, &status);
    CloseHandle(proc.hProcess);
    return ok ? static_cast<int>(status) : -1;
}
#else
inline int spawn(const files::path& program, const std::vector<std::string>& args,
                 const files::path& cwd, const files::path& streams) {
    std::vector<char*> argv{const_cast<char*>(program.c_str())};
    for (auto& s : args) argv.push_back(const_cast<char*>(s.c_str()));
    argv.push_back(nullptr);
    const files::path names[] = {streams / "stdin", streams / "stdout", streams / "stderr"};
    auto pid = fork();
    if (pid == -1) return -1;
    if (pid == 0) {
        for (int i = 0; i < 3; ++i) {
            int fd = open(names[i].c_str(), i ? O_WRONLY | O_CREAT | O_EXCL : O_RDONLY, 0600);
            if (fd < 0 || dup2(fd, i) == -1) _exit(126);
            if (fd != i) close(fd);
        }
        if (!cwd.empty() && chdir(cwd.c_str()) != 0) _exit(126);
        execv(program.c_str(), argv.data());
        _exit(127);
    }
    int status;
    while (waitpid(pid, &status, 0) < 0) if (errno != EINTR) return -1;
    return WIFEXITED(status) ? WEXITSTATUS(status) : -1;
}
#endif

inline bool read_file(const files::path& path, std::string& out) {
    std::ifstream f(path, std::ios::binary | std::ios::ate);
    auto n = f.tellg();
    if (n < 0 || n > (32 << 20)) return false;
    out.resize(static_cast<size_t>(n));
    f.seekg(0);
    return out.empty() || bool(f.read(out.data(), n));
}

inline int invoke(const files::path& program, const std::vector<std::string>& args,
                  const files::path& cwd, const std::string& input, std::string& out, std::string& err) {
    if (program.empty()) { err = "cpx executable was not found"; return -1; }
    for (auto& s : args) {
        if (s.find('\0') != s.npos) { err = "invalid cpx argument"; return -1; }
    }
    temporary streams;
    auto& dir = streams.path();
    if (dir.empty()) { err = "cannot create temporary directory"; return -1; }
    std::ofstream f(dir / "stdin", std::ios::binary);
    f.write(input.data(), input.size());
    f.close();
    if (!f) { err = "cannot prepare standard input"; return -1; }
    int status = spawn(program, args, cwd, dir);
    if (status < 0 || !read_file(dir / "stdout", out) || !read_file(dir / "stderr", err)) {
        err = "cannot run cpx or capture its output (32 MiB per stream)";
        return -1;
    }
    return status;
}

} // namespace cpx::project::detail
