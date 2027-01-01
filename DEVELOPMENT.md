# 開發與版本管理指南

作者：**HsiupoYeh**

> 這份文件記錄本專案的開發習慣、版本同步紀律，以及從 GitHub 取得專案後如何繼續開發。它是給維護者、未來的自己與想沿用相同流程的貢獻者閱讀的備忘錄；產品說明、安裝與建置方式請看同目錄的 `README.md`。

## 一、核心原則

- **穩定才同步到 Git**：開發在版本資料夾進行；需要同步時，才把已確認穩定的原始碼送到 GitHub。
- **版本資料夾是完整成品**：`v20270101a\` 這類資料夾包含原始碼、`exe\`、`models\`、文件與建置成果。
- **`backup\` 是本機歷史封存**：保存舊版完整資料夾、重點備份 zip 與 `MANIFEST.sha256`。
- **過去快照不回頭修改**：`backup\` 內既有的舊版資料夾與舊版 zip 一經封存即為唯讀歷史快照；後續文件修正、規範調整、口徑統一或程式修改，只套用到目前版本與後續版本，不回頭改寫過去快照（例如 `v20261227a`、`v20261227b` 保留封存現況，其資料夾與 zip 不變動）。
- **`GitHubRepo\` 資料夾一直保留**：`GitHubRepo\YehOpenCodeVoice\` 平常可空白或只留 `DEVELOPMENT.md`，代表目前沒有進行中的同步、處理完了；沒有 `.git\`、原始碼或完整 clone。
- **同步期間才暫時有 clone 檔案**：拉下來或推上去時，`GitHubRepo\YehOpenCodeVoice\` 可能暫時有 `.git\`、原始碼等 clone 內容；push 成功後清空，回到空白或只留 `DEVELOPMENT.md`。GitHub 上的 repo 才是穩定版歷史與 tag 的保存處。
- **大型產物不進 Git**：`exe\`、`models\`、`backup\`、版本 zip、安裝程式、暫存檔與使用者資料都不進 Git。
- **`main` 保持乾淨可建置**：不累積「再改一下」、「測試」、「fix」等無意義 commit。
- **預期公開，紀律公開分享**：GitHub 上的穩定版原始碼與 Release 都公開；這套「穩定才同步、Release 只放 Setup」的紀律不保密，清楚提供給所有訪客與貢獻者。
- **Release 只提供 Setup**：GitHub Release 每個版本只上傳 `YehOpenCodeVoice-Setup-v<版本>.exe`；`YehOpenCodeVoice.exe`、備份 zip 與 `models\` 都不上傳 Release，也不進 Git。`YehOpenCodeVoice-dev.exe` 只是 `build-dev.bat` 的暫時開發測試產物，用完即刪除，不留在版本資料夾。

## 二、工作區結構

外層工作區平常的樣子（不是 Git repo）：

```text
YehOpenCodeVoice\
├─ README.md                    # 入口：說明各區域用途與同步習慣
├─ v20270101a\                  # 目前版本：完整成品與開發位置
├─ backup\                      # 舊版封存
└─ GitHubRepo\                  # 保留在外層工作區的資料夾
   └─ YehOpenCodeVoice\         # 平常可空白或只留 DEVELOPMENT.md，代表處理完了
      └─ DEVELOPMENT.md         # 可選：與版本資料夾的 DEVELOPMENT.md 相同
```

- 平常的 `GitHubRepo\YehOpenCodeVoice\` 沒有 `.git\`、原始碼或建置產物。
- 空白是正常的完成狀態；只留 `DEVELOPMENT.md` 也是正常的完成狀態。
- 只有要拉下來或推上去時，才把 repo clone 進來；同步期間可能暫時有 clone 的檔案，內容如下（也可改用其他暫存位置）：

```text
GitHubRepo\YehOpenCodeVoice\    # 同步期間的 Git repo 根目錄
├─ .git\                        # 平常不存在；push 後隨 clone 內容清空
├─ .gitignore                   # repo 專屬，同步時保留，不要覆蓋
├─ .gitattributes               # repo 專屬，同步時保留，不要覆蓋
├─ DEVELOPMENT.md               # 與版本資料夾的 DEVELOPMENT.md 一致
├─ README.md                    # GitHub 首頁的完整技術文件
├─ build.bat、build-dev.bat
├─ src\（含 vendor\）、installer\、doc\、licenses\、icon\
├─ exe\                         # ignored，不進 Git
└─ models\                      # ignored，不進 Git
```

### 各區域角色

| 位置 | 角色 | 是否直接編輯 |
|---|---|---|
| `v20270101a\`（或下一個版本資料夾） | 開發、測試、建置與完整成品 | 是 |
| `backup\` | 舊版完整資料夾、重點 zip、MANIFEST | 否 |
| `GitHubRepo\YehOpenCodeVoice\` | 平常可空白或只留 `DEVELOPMENT.md`；同步期間才是暫存 clone，push 後清空 | 平常只維護 `DEVELOPMENT.md`；同步時才處理 clone |
| GitHub 上的 repo | 穩定版原始碼、Git 歷史與 tag 的永久保存處 | 透過 push 更新 |

## 三、開發循環 SOP

同版小修（文件、前端小改、錯誤修正等未改變對外功能或版本組成者）可在同一個版本資料夾持續進行，不必每次開新版本；只有對外功能或版本組成變更時，才建立下一個版本資料夾並執行完整封存流程。

1. 從目前版本建立下一個版本資料夾，例如複製 `v20270101a\` 成 `v20261231a\`；新版本在新資料夾內開發。
2. 在版本資料夾內修改原始碼、文件與安裝腳本，使用 `build-dev.bat` 或 `build.bat` 建置與驗證；`build-dev.bat` 產生的 `YehOpenCodeVoice-dev.exe` 僅供當次測試，測試完立即刪除。
3. 下一個版本穩定後：
   - 把舊版完整資料夾移入 `backup\`。
   - 將新版本資料夾排除 `exe\` 與 `models\` 後壓縮成 `backup\<版本>.zip`。
   - 更新 `backup\MANIFEST.sha256`，記錄 `backup\` 內所有備份檔案。
   - `backup\` 最多保留最近 3 個未壓縮版本資料夾；各版本 zip 與 `MANIFEST.sha256` 保留。
4. 需要同步到 GitHub 時，先讓 `GitHubRepo\YehOpenCodeVoice\` 保持空白；若裡面有 `DEVELOPMENT.md`，先把它移開（版本資料夾已有同一份），或改用其他暫存位置。再把 repo clone 進去；若已有暫存 clone，先更新到最新 `main`。
5. 把穩定版原始碼、腳本、文件與更新後的 `DEVELOPMENT.md` 同步進暫存 clone，保留 repo 的 `.gitignore` 與 `.gitattributes`。
6. 在暫存 clone 內執行測試與差異檢查，確認沒有大型產物或私密資料。
7. 建立 release commit，標記與版本資料夾同名的 tag，例如 `v20270101a`。
8. 把 commit 與 tag 都 push 到 GitHub，並確認 GitHub 已收到。
9. 在 GitHub 為同名 tag 建立 Release：只上傳 `exe\YehOpenCodeVoice-Setup-v<版本>.exe`，在說明填入版本變更、升級注意事項與 Setup 的 SHA-256；發布後下載一次核對 SHA-256。
10. 確認推送與 Release 都成功後，清空 `GitHubRepo\YehOpenCodeVoice\` 內 clone 的檔案（包含 `.git\`），回到空白或只放回 `DEVELOPMENT.md`；保留 `GitHubRepo\` 資料夾。
11. 更新外層 `README.md` 的目前版本指標。

版本備份的完整規則仍以版本資料夾內 `README.md` 的「目錄結構與備份規範」為準。

## 四、同步到 GitHub repo 的規則

### 要同步的內容

- 原始碼：`src\`
- 建置腳本：`build.bat`、`build-dev.bat`
- 安裝程式與素材：`installer\`、`icon\`
- 文件與授權：`doc\`、`licenses\`、`DEVELOPMENT.md`
- 離線建置相依：`src\vendor\`
- `README.md`：同步為 GitHub 上自包含的版本。版本資料夾的 `README.md` 保留指向外層入口的 `../README.md` 連結；只在同步進暫存 clone／repo 時移除或改寫該連結，不要反向刪除版本資料夾那一行

版本資料夾內的 `DEVELOPMENT.md` 是該版本留下的文件快照；穩定同步時一併更新到暫存 clone 的根目錄，以及平常放在 `GitHubRepo\YehOpenCodeVoice\DEVELOPMENT.md` 的那份。三處內容應保持一致。

### 不要同步的內容

- `exe\`、`models\`
- `backup\`、版本 zip、`MANIFEST.sha256`
- `src\rsrc.syso`、`*.prod`、`*.bak`、暫存檔
- 使用者資料：`config\`、`data\`、`logs\`、`url.txt`、`recovery.json`
- 私鑰、憑證、真實 Webhook 或任何秘密

### Repo 專屬檔案

同步時保留 repo 自己的：

- `.gitignore`
- `.gitattributes`

不要用版本資料夾的內容覆蓋或刪除這些檔案。`DEVELOPMENT.md` 則由版本資料夾同步到 repo，兩邊保持一致。

### 同步後檢查

- repo 內追蹤的原始碼、腳本、安裝素材與版本資料夾一致。
- `git status` 沒有出現 `exe\`、`models\`、`backup\`、zip 或私密資料。
- 測試與建置通過。
- repo 的 `README.md` 沒有連到 repo 外的失效連結。

## 五、Git 歷史與 commit 紀律

- `main` 只放已同步的穩定版本；通常一個版本對應一個 release commit，必要時才對同一版本補充後續修正 commit。
- 同步時建立有意義的 release commit，例如：

```text
release: v20270101a
```

- 在該 commit 標記同名版本 tag，例如 `v20270101a`。
- GitHub 的首個穩定 tag 是 `v20261227b`；`v20261227a` 是本機舊制封存，不上 GitHub，也沒有 tag 與 Release。
- 每個 release commit 與上一個穩定 tag 之間的 diff，就是這次穩定版週期的完整變更，相當於一次乾淨的 release PR；訪客只要比較兩個 tag（例如 `v20261227b...v20270101a`）就能看到「這一版改了什麼」，不必從零碎的 WIP commit 裡撈。
- 開發期間的 WIP、測試與反覆修正只留在本機版本資料夾，不進 `main`。
- 若需要分支開發，分支上的 WIP commit 在合併前 squash 成有意義的 commit。
- 大型產物與私密資料絕不能 commit；一旦進入 Git 歷史，清除非常麻煩。

### Commit 歷史不一定等於本機版本數量

Git 歷史只記錄實際同步到 repo 的內容，因此：

- 本機版本可能比 Git 歷史多：`v20261227a` 只留在 `backup\`，是本機舊制封存，未上 GitHub、無 tag／Release；GitHub 歷史與首個 tag 從 `v20261227b` 開始。
- 多個版本可能合併成一次同步 commit。
- 同一版本可能因補充文件或修正而有多個後續 commit。
- 部分實驗版本可能完全沒有同步。

因此不要用 commit 數量推斷版本數量；實際版本對應以 tag、commit 內容與同步紀錄為準。

## 六、從 GitHub clone 後如何繼續開發

GitHub repo 只包含穩定版原始碼，不包含外層版本資料夾、`backup\`、`exe\` 與 `models\`。clone 後若想沿用本專案的開發習慣：

1. 把 repo clone 到 `GitHubRepo\YehOpenCodeVoice\`（若裡面還留著 `DEVELOPMENT.md`，先移開），或另用其他暫存位置。
2. 查看最新穩定 tag，例如 `v20270101a`。
3. 要重現目前版本，就將該 tag 的內容匯出成外層 `v20270101a\`；要開發下一版，則另建新的版本資料夾，例如 `v20261231a\`，以最新穩定 tag 為基礎開發。
4. 準備不進 Git 的 `models\sherpa\`：可從 GitHub Releases 的 Setup、官方模型包或團隊提供的檔案取得。
5. 準備建置工具：Go 1.27.x、`rsrc.exe`（`build.bat` 找不到時會嘗試 `go install`，離線環境要先備妥）與 NSIS 3.13（找不到時 `build.bat` 會跳過 Setup 建置）。
6. 在版本資料夾內使用 `build.bat` 與 `build-dev.bat` 建置、測試；`build-dev.bat` 產生的 `YehOpenCodeVoice-dev.exe` 僅供當次測試，測試完立即刪除。
7. 穩定後，把應追蹤的原始碼、腳本與文件同步回暫存 clone，執行測試，建立 release commit、標記 tag 並 push。
8. 確認 GitHub 已收到 commit 與 tag 後，清空暫存 clone；`GitHubRepo\YehOpenCodeVoice\` 可保持空白或只放回 `DEVELOPMENT.md`。

### 維護者：push 後清空暫存 clone，保留資料夾

`GitHubRepo\` 資料夾一直保留；`GitHubRepo\YehOpenCodeVoice\` 平常可空白或只留 `DEVELOPMENT.md`，代表處理完了。同步時拉下來或推上去的檔案只是暫時的；只要確認 commit 與 tag 都已 push 到 GitHub，就可以清空 clone 內容（包含 `.git\`），回到空白或只放回 `DEVELOPMENT.md`。

注意：只 commit 而尚未 push 時不可清空暫存 clone，否則 commit 與 tag 會隨著本機 `.git\` 一起消失。也不要因為資料夾暫時空白就把它刪掉，空白是正常的完成狀態。

### `git pull` 的限制

`git pull` 只會更新當時的暫存 clone，不會自動更新外層版本資料夾，也不會自動合併你正在開發的修改。

若上游發布新穩定版，而本機正在開發，需自行：

- 以最新 tag 建立新的版本資料夾，再移植本機修改；或
- 手動比對差異後合併。

### 沒有 repo 寫入權限時

請 fork repo，在分支開發並開 PR。`main` 只保留已穩定的版本，不要假設 `main` 會包含開發中的 WIP。

## 七、本地開發與 GitHub 訪客狀態對照

| 項目 | 本地開發（外層工作區） | GitHub 訪客（GitHub 上的 repo） |
|---|---|---|
| 工作位置 | 版本資料夾，例如 `v20270101a\` | `main` 分支 |
| 內容 | 完整成品：原始碼、`exe\`、`models\`、Setup、建置輸出 | 僅已同步的穩定版原始碼、腳本、文件、`src\vendor\` |
| 開發中修改 | 可直接看到與測試 | 看不到；穩定後才同步 |
| 舊版資料 | `backup\` 內有未壓縮舊版、zip 與 `MANIFEST.sha256` | Git commit 歷史與 tag，只包含實際同步過的版本 |
| 版本數量 | 以本機版本資料夾為準 | Commit 數量不一定等於本機版本數量 |
| 版本標示 | 資料夾名稱，例如 `v20270101a\` | 實際同步後建立的 tag，例如 `v20270101a` |
| `.git\` | 平常不存在；只在拉下來／推上去的同步期間暫時存在，完成後清空 | 訪客不會看到 `.git\` 目錄 |
| 大型產物 | `exe\`、`models\` 留在本機 | 不進 Git、不出現在 repo |
| GitHub Release | 由版本資料夾的 Setup 上傳；單一主程式與 dev 版只留在本機 | 只提供 Setup 與版本說明；原始碼 zip／tar.gz 由 GitHub 依 tag 自動產生 |
| `GitHubRepo\YehOpenCodeVoice\` | 平常可空白或只留 `DEVELOPMENT.md`（處理完了）；同步期間可能暫時有 clone 的檔案 | 永久保存在 GitHub 上的穩定版歷史與 tag |

## 八、公開與 Release 策略

### 預期公開，紀律公開分享

- 本專案預期就是公開：穩定版原始碼與 GitHub Release 都公開，並把「穩定才同步、Release 只放 Setup」的紀律清楚分享給所有訪客與貢獻者，不需要保密。
- 只把已確認穩定的版本同步到 GitHub：`main` 只放已同步的穩定版本（release commit 與同名 tag），開發中的 WIP、實驗版與被淘汰的版本都留在本機版本資料夾與 `backup\`，不會 commit 進公開歷史。
- 一旦公開就收不回來：原始碼可被 clone、fork、鏡像，Release 安裝檔可被下載、轉傳與快取；之後刪除 Release 或下架只能阻止新的存取，無法收回既有副本。若不小心公開敏感內容，必須更換或撤銷對應憑證、修正問題並重新發布。
- 穩定不等於安全：每次 push／Publish 前仍須依下一節完成秘密、憑證、漏洞、授權與大型產物檢查；未確認前不要 push 或發布。

### Release 只提供 Setup

- 自 `v20261227b` 起，每個穩定 tag 建立一個 GitHub Release，只上傳該版本資料夾 `exe\` 內的 Setup：
  - `YehOpenCodeVoice-Setup-v20270101a.exe`（本文件所屬版本範例）
- 不上傳 `YehOpenCodeVoice.exe`、`backup\*.zip`、`backup\MANIFEST.sha256` 或 `models\`；`YehOpenCodeVoice.exe` 留在本機版本資料夾的 `exe\`，`build-dev.bat` 產生的 `YehOpenCodeVoice-dev.exe` 僅供當次開發測試，用完即刪除。
- Release 說明應包含版本、日期、主要變更、安裝／升級注意事項與 Setup 的 SHA-256；安裝檔本身不 commit 進 Git 歷史。
- GitHub 依 tag 自動產生的 Source code zip／tar.gz 屬於原始碼下載，不是上傳的安裝檔；不需要另外上傳 `backup\v20270101a.zip`。
- Release 發布後實際下載一次，核對 SHA-256 與本機 Setup 一致。

## 九、兩種分享方式

本專案有兩種互補的分享方式，依目的選用，不互相取代。

### GitHub 公開 repo + Release

- 正式對外發布：穩定版原始碼同步到 GitHub repo，建立 release commit 與同名 tag；Setup 上傳到同名 tag 的 Release。
- 提供版本控制、diff、tag、公開下載與穩定版的異地備份。
- 不是本機完整資料夾的鏡像：`exe\`、`models\`、`backup\` 不進 Git；Release 只放 Setup。
- 適合訪客、貢獻者與一般使用者。

### 整包 zip（本機／離線分享）

- 目的：一次把完整工作現場交給別人、移到另一台電腦，或做離線保存。
- 完整封存包含外層 `README.md`、目前版本資料夾（原始碼、`exe\`、`models\`、Setup、`DEVELOPMENT.md`）、`backup\`（舊版完整資料夾、舊版 zip、`MANIFEST.sha256`）；`GitHubRepo\YehOpenCodeVoice\` 可保持空白或只留 `DEVELOPMENT.md`。
- 整包沒有 Git 歷史，只是當下快照；檔案較大且含舊版與重複產物；舊版可能有已知問題，接收者應以目前版本為準。
- 若只要分享目前版本，可只包 `README.md` 與 `v20270101a\`（已含 `DEVELOPMENT.md`）；要完整封存才把 `backup\` 一起包入，並在檔名標明 `full` 或 `with-backup`，例如 `YehOpenCodeVoice-v20270101a-full.zip`。
- 壓縮前必須確認沒有混入 `config\`、`data\`、`logs\`、`url.txt`、`recovery.json`、真實 Webhook、憑證、私鑰、暫存檔或個人資料；若曾把使用者資料放進外層工作區，要先排除。
- 若 `GitHubRepo\YehOpenCodeVoice\` 暫時有 clone（含 `.git\`、原始碼或同步中的檔案），壓縮前先清空，不要包入暫存 clone。
- 整包 zip 屬於本機／離線分享，不上傳到 Release（目前 Release 只放 Setup），也不 commit 進 repo。
- 可另附整包 ZIP 的 SHA-256，方便接收者核對。

兩者互補：GitHub 是穩定版的版本控制與公開下載；整包 zip 是完整工作現場的離線快照。

## 十、發布前檢查清單

- [ ] 版本資料夾內的測試與建置通過
- [ ] 舊版已移入 `backup\`，新版本 zip 與 `MANIFEST.sha256` 已更新且核對通過
- [ ] 外層 `README.md` 的目前版本與路徑正確
- [ ] 已檢查公開內容：沒有敏感內容、憑證、明顯漏洞或不願公開的資料；未確認前不 push 或不發布
- [ ] 同步到 repo 的只有應追蹤的原始碼、腳本、文件與 `src\vendor\`
- [ ] repo 內沒有 `exe\`、`models\`、`backup\`、zip、私鑰或真實憑證
- [ ] repo `README.md` 沒有指向 repo 外的連結
- [ ] 已建立 release commit 與同名 tag
- [ ] 已把 commit 與 tag 都 push 到 GitHub 並確認遠端收到
- [ ] 已建立 GitHub Release，只上傳 Setup，說明含 SHA-256，且下載核對一致
- [ ] 大型產物已放在 Git 以外的地方保存
- [ ] 推送與 Release 成功後，已清空暫存 clone；`GitHubRepo\YehOpenCodeVoice\` 保留並回到空白或只留 `DEVELOPMENT.md`
- [ ] 若另外壓縮整包 zip 分享：已確認不含 `config\`、`data\`、`logs\`、`url.txt`、`recovery.json`、憑證、私鑰或暫存 clone；檔名與內容範圍一致

## 十一、不要做的事

- 不要因為文件修正或規範調整而回頭修改 `backup\` 內既有的過去快照（舊版資料夾、舊版 zip 與其 MANIFEST 紀錄）；舊版是歷史證據，修改只針對目前版本與後續版本。
- 不要刪除 `GitHubRepo\` 或 `GitHubRepo\YehOpenCodeVoice\` 資料夾；平常空白是正常的完成狀態。
- 不要在 `GitHubRepo\YehOpenCodeVoice\` 還留著 `DEVELOPMENT.md` 時直接 clone 進去；請先移開，或改用其他暫存位置。
- 不要在 commit 與 tag 尚未 push 時清空暫存 clone，否則 commit 與 tag 會消失。
- 不要直接把 `v20270101a\` 整包加進 Git。
- 不要把 `backup\`、`exe\`、`models\`、zip 或安裝程式 commit 進 repo。
- 不要把 `YehOpenCodeVoice.exe`、備份 zip、`MANIFEST.sha256` 或 `models\` 上傳到 Release；也不要保留 `build-dev.bat` 產生的 `YehOpenCodeVoice-dev.exe`。
- 不要把整包 zip 上傳到 Release 或 commit 進 repo（目前 Release 只放 Setup）。
- 不要把含 `config\`、`data\`、`logs\`、`url.txt`、`recovery.json`、憑證或暫存 clone 的資料夾壓縮給別人。
- 不要把 WIP、實驗版或尚未確認安全的版本 push 到公開 repo 或發 Release。
- 不要以為刪除 Release 能收回已公開的原始碼、fork、鏡像或已下載的安裝檔。
- 不要把「穩定版」當成免檢查；公開前仍要完成秘密、憑證與漏洞檢查。
- 不要同時手動編輯版本資料夾與 repo 內的同一份原始碼或 `DEVELOPMENT.md`，造成兩邊分叉；請在版本資料夾修改，穩定同步時再更新 repo。
- 不要以為 `git pull` 會更新外層版本資料夾。
- 不要用 commit 數量判斷本機有幾個版本。
- 不要把開發中的 WIP 推上 `main`。
