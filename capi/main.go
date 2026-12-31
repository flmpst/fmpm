package main

/*
#include <stdlib.h>
#define FMPM_BUILDING_CGO 1
#include "fmpm.h"
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"runtime/cgo"
	"strings"
	"sync"
	"unsafe"

	"github.com/flmpst/fmpm/internal/tx"
	"github.com/flmpst/fmpm/pkg/fmpm"
)

func main() {}

type clientState struct {
	mu               sync.Mutex
	client           *fmpm.Client
	lastErrC         *C.char
	offlinePlanJSONC *C.char
}

func (s *clientState) setErr(msg string) {
	if s.lastErrC != nil {
		C.free(unsafe.Pointer(s.lastErrC))
		s.lastErrC = nil
	}
	if msg != "" {
		s.lastErrC = C.CString(msg)
	}
}

func (s *clientState) setOfflinePlanJSON(msg string) {
	if s.offlinePlanJSONC != nil {
		C.free(unsafe.Pointer(s.offlinePlanJSONC))
		s.offlinePlanJSONC = nil
	}
	if msg != "" {
		s.offlinePlanJSONC = C.CString(msg)
	}
}

func (s *clientState) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		_ = s.client.Close()
		s.client = nil
	}
	if s.lastErrC != nil {
		C.free(unsafe.Pointer(s.lastErrC))
		s.lastErrC = nil
	}
	if s.offlinePlanJSONC != nil {
		C.free(unsafe.Pointer(s.offlinePlanJSONC))
		s.offlinePlanJSONC = nil
	}
}

type cachedPkg struct {
	name        *C.char
	version     *C.char
	arch        *C.char
	description *C.char
	repository  *C.char
	impact      *C.char
}

type pkgListState struct {
	items []cachedPkg
}

func newPkgListState(pkgs []fmpm.RepoPackage) *pkgListState {
	ls := &pkgListState{items: make([]cachedPkg, len(pkgs))}
	for i, p := range pkgs {
		ls.items[i] = cachedPkg{
			name:        C.CString(p.Name),
			version:     C.CString(p.Version),
			arch:        C.CString(p.Architecture),
			description: C.CString(p.Description),
			repository:  C.CString(p.Repository),
			impact:      C.CString(p.Impact),
		}
	}
	return ls
}

func (ls *pkgListState) close() {
	for _, it := range ls.items {
		C.free(unsafe.Pointer(it.name))
		C.free(unsafe.Pointer(it.version))
		C.free(unsafe.Pointer(it.arch))
		C.free(unsafe.Pointer(it.description))
		C.free(unsafe.Pointer(it.repository))
		C.free(unsafe.Pointer(it.impact))
	}
	ls.items = nil
}

type cachedRepo struct {
	name     *C.char
	url      *C.char
	priority C.int32_t
}

type repoListState struct {
	items []cachedRepo
}

func newRepoListState(repos []fmpm.RepoSummary) *repoListState {
	ls := &repoListState{items: make([]cachedRepo, len(repos))}
	for i, r := range repos {
		ls.items[i] = cachedRepo{
			name:     C.CString(r.Name),
			url:      C.CString(r.URL),
			priority: C.int32_t(r.Priority),
		}
	}
	return ls
}

func (ls *repoListState) close() {
	for _, it := range ls.items {
		C.free(unsafe.Pointer(it.name))
		C.free(unsafe.Pointer(it.url))
	}
	ls.items = nil
}

var emptyCString = C.CString("")

func getClientState(h C.fmpm_client_handle_t) (*clientState, bool) {
	if h == 0 {
		return nil, false
	}
	v, ok := cgo.Handle(h).Value().(*clientState)
	return v, ok && v != nil
}

func getPkgListState(h C.fmpm_pkg_list_handle_t) (*pkgListState, bool) {
	if h == 0 {
		return nil, false
	}
	v, ok := cgo.Handle(h).Value().(*pkgListState)
	return v, ok && v != nil
}

func getRepoListState(h C.fmpm_repo_list_handle_t) (*repoListState, bool) {
	if h == 0 {
		return nil, false
	}
	v, ok := cgo.Handle(h).Value().(*repoListState)
	return v, ok && v != nil
}

//export fmpm_abi_version
func fmpm_abi_version() C.uint32_t {
	return C.uint32_t(C.FMPM_ABI_VERSION)
}

//export fmpm_client_open
func fmpm_client_open(rootDir *C.char, outErr *C.fmpm_err_t) C.fmpm_client_handle_t {
	setOutErr := func(code C.fmpm_err_t) {
		if outErr != nil {
			*outErr = code
		}
	}
	defer func() {
		if recover() != nil {
			setOutErr(C.FMPM_ERR_INTERNAL)
		}
	}()

	root := "/"
	if rootDir != nil {
		if s := strings.TrimSpace(C.GoString(rootDir)); s != "" {
			root = s
		}
	}

	c, err := fmpm.Open(root)
	if err != nil {
		setOutErr(C.FMPM_ERR_IO)
		return 0
	}

	st := &clientState{client: c}
	setOutErr(C.FMPM_OK)
	return C.fmpm_client_handle_t(cgo.NewHandle(st))
}

//export fmpm_client_free
func fmpm_client_free(h C.fmpm_client_handle_t) {
	if h == 0 {
		return
	}
	defer func() { _ = recover() }()
	ch := cgo.Handle(h)
	if st, ok := ch.Value().(*clientState); ok && st != nil {
		st.close()
	}
	ch.Delete()
}

//export fmpm_client_last_error
func fmpm_client_last_error(h C.fmpm_client_handle_t) *C.char {
	st, ok := getClientState(h)
	if !ok {
		return emptyCString
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastErrC == nil {
		return emptyCString
	}
	return st.lastErrC
}

//export fmpm_client_sync_repos
func fmpm_client_sync_repos(h C.fmpm_client_handle_t) (rc C.fmpm_err_t) {
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.client.SyncAllRepos(); err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}
	st.setErr("")
	return C.FMPM_OK
}

//export fmpm_client_list_repos
func fmpm_client_list_repos(h C.fmpm_client_handle_t, outList *C.fmpm_repo_list_handle_t) (rc C.fmpm_err_t) {
	if outList == nil {
		return C.FMPM_ERR_INVALID_ARG
	}
	*outList = 0
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	repos, err := st.client.RepoList()
	if err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}
	st.setErr("")
	*outList = C.fmpm_repo_list_handle_t(cgo.NewHandle(newRepoListState(repos)))
	return C.FMPM_OK
}

//export fmpm_client_repo_add
func fmpm_client_repo_add(h C.fmpm_client_handle_t, name, url *C.char, priority C.int32_t) (rc C.fmpm_err_t) {
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	if name == nil || url == nil {
		st.mu.Lock()
		st.setErr("name and url must not be null")
		st.mu.Unlock()
		return C.FMPM_ERR_INVALID_ARG
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.client.RepoAdd(C.GoString(name), C.GoString(url), int(priority)); err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}
	st.setErr("")
	return C.FMPM_OK
}

//export fmpm_client_repo_remove
func fmpm_client_repo_remove(h C.fmpm_client_handle_t, name *C.char) (rc C.fmpm_err_t) {
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	if name == nil {
		st.mu.Lock()
		st.setErr("name must not be null")
		st.mu.Unlock()
		return C.FMPM_ERR_INVALID_ARG
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.client.RepoRemove(C.GoString(name)); err != nil {
		st.setErr(err.Error())
		if strings.Contains(err.Error(), "not found") {
			return C.FMPM_ERR_NOT_FOUND
		}
		return C.FMPM_ERR_IO
	}
	st.setErr("")
	return C.FMPM_OK
}

//export fmpm_repo_list_count
func fmpm_repo_list_count(h C.fmpm_repo_list_handle_t) C.size_t {
	ls, ok := getRepoListState(h)
	if !ok {
		return 0
	}
	return C.size_t(len(ls.items))
}

//export fmpm_repo_list_get
func fmpm_repo_list_get(h C.fmpm_repo_list_handle_t, index C.size_t, outInfo *C.fmpm_repo_info_t) C.fmpm_err_t {
	ls, ok := getRepoListState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	if outInfo == nil {
		return C.FMPM_ERR_INVALID_ARG
	}
	if outInfo.struct_size < C.size_t(unsafe.Sizeof(*outInfo)) {
		return C.FMPM_ERR_STRUCT_SIZE
	}
	idx := int(index)
	if idx < 0 || idx >= len(ls.items) {
		return C.FMPM_ERR_OUT_OF_RANGE
	}
	it := ls.items[idx]
	outInfo.name = it.name
	outInfo.url = it.url
	outInfo.priority = it.priority
	return C.FMPM_OK
}

//export fmpm_repo_list_free
func fmpm_repo_list_free(h C.fmpm_repo_list_handle_t) {
	if h == 0 {
		return
	}
	defer func() { _ = recover() }()
	ch := cgo.Handle(h)
	if ls, ok := ch.Value().(*repoListState); ok && ls != nil {
		ls.close()
	}
	ch.Delete()
}

//export fmpm_client_search_packages
func fmpm_client_search_packages(h C.fmpm_client_handle_t, query *C.char, outList *C.fmpm_pkg_list_handle_t) (rc C.fmpm_err_t) {
	if outList == nil {
		return C.FMPM_ERR_INVALID_ARG
	}
	*outList = 0
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	if query == nil {
		st.mu.Lock()
		st.setErr("query must not be null")
		st.mu.Unlock()
		return C.FMPM_ERR_INVALID_ARG
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	pkgs, err := st.client.SearchPackages(C.GoString(query))
	if err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}
	st.setErr("")
	*outList = C.fmpm_pkg_list_handle_t(cgo.NewHandle(newPkgListState(pkgs)))
	return C.FMPM_OK
}

//export fmpm_client_get_package
func fmpm_client_get_package(h C.fmpm_client_handle_t, name *C.char, outSingle *C.fmpm_pkg_list_handle_t) (rc C.fmpm_err_t) {
	if outSingle == nil {
		return C.FMPM_ERR_INVALID_ARG
	}
	*outSingle = 0
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	if name == nil {
		st.mu.Lock()
		st.setErr("name must not be null")
		st.mu.Unlock()
		return C.FMPM_ERR_INVALID_ARG
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	pkg, err := st.client.PackageInfo(C.GoString(name))
	if err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_NOT_FOUND
	}
	st.setErr("")
	*outSingle = C.fmpm_pkg_list_handle_t(cgo.NewHandle(newPkgListState([]fmpm.RepoPackage{*pkg})))
	return C.FMPM_OK
}

//export fmpm_client_list_installed
func fmpm_client_list_installed(h C.fmpm_client_handle_t, outList *C.fmpm_pkg_list_handle_t) (rc C.fmpm_err_t) {
	if outList == nil {
		return C.FMPM_ERR_INVALID_ARG
	}
	*outList = 0
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	installed, err := st.client.ListInstalled()
	if err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}
	pkgs := make([]fmpm.RepoPackage, 0, len(installed))
	for _, ip := range installed {
		var meta struct {
			Description string `json:"description"`
		}
		if ip.MetaJSON != "" {
			_ = json.Unmarshal([]byte(ip.MetaJSON), &meta)
		}
		repo := ip.Repository
		if repo == "" {
			repo = "installed"
		}
		pkgs = append(pkgs, fmpm.RepoPackage{
			Name:         ip.Name,
			Version:      ip.Version,
			Architecture: ip.Arch,
			Description:  meta.Description,
			Repository:   repo,
			Impact:       ip.Impact,
		})
	}
	st.setErr("")
	*outList = C.fmpm_pkg_list_handle_t(cgo.NewHandle(newPkgListState(pkgs)))
	return C.FMPM_OK
}

//export fmpm_pkg_list_count
func fmpm_pkg_list_count(h C.fmpm_pkg_list_handle_t) C.size_t {
	ls, ok := getPkgListState(h)
	if !ok {
		return 0
	}
	return C.size_t(len(ls.items))
}

//export fmpm_pkg_list_get
func fmpm_pkg_list_get(h C.fmpm_pkg_list_handle_t, index C.size_t, outInfo *C.fmpm_pkg_info_t) C.fmpm_err_t {
	ls, ok := getPkgListState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	if outInfo == nil {
		return C.FMPM_ERR_INVALID_ARG
	}
	if outInfo.struct_size < C.size_t(unsafe.Sizeof(*outInfo)) {
		return C.FMPM_ERR_STRUCT_SIZE
	}
	idx := int(index)
	if idx < 0 || idx >= len(ls.items) {
		return C.FMPM_ERR_OUT_OF_RANGE
	}
	it := ls.items[idx]
	outInfo.name = it.name
	outInfo.version = it.version
	outInfo.arch = it.arch
	outInfo.description = it.description
	outInfo.repository = it.repository
	outInfo.impact = it.impact
	return C.FMPM_OK
}

//export fmpm_pkg_list_free
func fmpm_pkg_list_free(h C.fmpm_pkg_list_handle_t) {
	if h == 0 {
		return
	}
	defer func() { _ = recover() }()
	ch := cgo.Handle(h)
	if ls, ok := ch.Value().(*pkgListState); ok && ls != nil {
		ls.close()
	}
	ch.Delete()
}

//export fmpm_client_install_local
func fmpm_client_install_local(h C.fmpm_client_handle_t, paths **C.char, pathCount C.size_t, flags C.uint32_t) (rc C.fmpm_err_t) {
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	if paths == nil || pathCount == 0 {
		st.mu.Lock()
		st.setErr("paths must not be empty")
		st.mu.Unlock()
		return C.FMPM_ERR_INVALID_ARG
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	cSlice := unsafe.Slice(paths, int(pathCount))
	goPaths := make([]string, 0, len(cSlice))
	for _, p := range cSlice {
		if p != nil {
			goPaths = append(goPaths, C.GoString(p))
		}
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	opts := tx.InstallOptions{
		Overwrite:    (flags & C.FMPM_INSTALL_OVERWRITE) != 0,
		Manual:       (flags & C.FMPM_INSTALL_MANUAL) != 0,
		ForceOnline:  (flags & C.FMPM_INSTALL_FORCE_ONLINE) != 0,
		ForceOffline: (flags & C.FMPM_INSTALL_FORCE_OFFLINE) != 0,
	}
	if _, _, err := st.client.InstallLocal(goPaths, opts); err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}
	st.setErr("")
	return C.FMPM_OK
}

//export fmpm_client_apply_offline
func fmpm_client_apply_offline(h C.fmpm_client_handle_t) (rc C.fmpm_err_t) {
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.client.ApplyOffline(); err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}
	st.setErr("")
	return C.FMPM_OK
}

//export fmpm_client_recover
func fmpm_client_recover(h C.fmpm_client_handle_t) (rc C.fmpm_err_t) {
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := st.client.Recover(); err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}
	st.setErr("")
	return C.FMPM_OK
}

//export fmpm_client_status
func fmpm_client_status(h C.fmpm_client_handle_t, outStatus *C.fmpm_status_t) (rc C.fmpm_err_t) {
	st, ok := getClientState(h)
	if !ok {
		return C.FMPM_ERR_INVALID_HANDLE
	}
	if outStatus == nil {
		return C.FMPM_ERR_INVALID_ARG
	}
	if outStatus.struct_size < C.size_t(unsafe.Sizeof(*outStatus)) {
		return C.FMPM_ERR_STRUCT_SIZE
	}
	defer func() {
		if r := recover(); r != nil {
			st.mu.Lock()
			st.setErr(fmt.Sprintf("internal panic: %v", r))
			st.mu.Unlock()
			rc = C.FMPM_ERR_INTERNAL
		}
	}()

	st.mu.Lock()
	defer st.mu.Unlock()

	plan, err := st.client.PendingOfflineUpdate()
	if err != nil {
		st.setErr(err.Error())
		return C.FMPM_ERR_IO
	}

	if plan != nil {
		raw, _ := json.Marshal(plan)
		st.setOfflinePlanJSON(string(raw))
		outStatus.has_offline_plan = 1
		outStatus.offline_plan_json = st.offlinePlanJSONC
	} else {
		st.setOfflinePlanJSON("")
		outStatus.has_offline_plan = 0
		outStatus.offline_plan_json = emptyCString
	}

	if st.client.HasInterruptedJournal() {
		outStatus.has_interrupted_journal = 1
	} else {
		outStatus.has_interrupted_journal = 0
	}
	if st.client.NeedsReboot() {
		outStatus.needs_reboot = 1
	} else {
		outStatus.needs_reboot = 0
	}

	st.setErr("")
	return C.FMPM_OK
}
