# AI 專用說明：遠端網頁控制（remote-control）

本文件給 AI 代理閱讀。YehOpenCodeVoice 內建「遠端網頁控制」：AI 用 ego lite（ego-browser）指定的**單一瀏覽器分頁**，可以暫時交給使用者在 OpenCode 網頁版（手機／平板／電腦）上親自操作（例如登入、輸入驗證碼、勾選同意、處理只有使用者能做的事）。

- **使用需求**：這台電腦必須已安裝 **ego lite**（內含 `ego-browser`）並完成首次設定；目前已測試版本為 **ego lite 0.6.6.32**。**ego lite 只能安裝在官方安裝程式的預設安裝位置**（`%USERPROFILE%\.local\share\ego\active_version_dir\ego-browser.exe`）；**不接受可攜版或其他自訂路徑**（即使 PATH 裡有 `ego-browser` 也不會被採用）。
- **檢查 ego 是否已安裝**：YehOpenCodeVoice 提供 `YehOpenCodeVoice.exe remote-control check`，不必提交分頁就能檢查 ego lite 是否安裝在預設位置並顯示版本（已安裝時輸出例如「已安裝 ego lite 0.6.6.32：<路徑>」）。離開碼 `0` 表示已安裝，`1` 表示找不到（會提示先安裝官方 ego lite 至預設位置）。`submit` 前若不確定，先執行這個指令確認；`submit` 本身找不到時也會失敗並回報「找不到 ego-browser…」。
- **未安裝 ego lite 時**：只有遠端網頁控制無法使用，其餘語音與推播功能不受影響。引擎的 `/__voice/remote/status` 會回報 `egoInstalled:false`（`egoVersion` 為空），使用者 OpenCode 網頁版的語音設定面板「遠端網頁控制」區塊會顯示紅色警示「未偵測到 ego lite（ego-browser）…」並將「遠端控制提示詞」「重新調整畫面」「開始遠端控制」三個按鈕一律灰色停用；此時請不要嘗試 `submit`，先請使用者安裝官方 ego lite 至預設位置。安裝後使用者重新整理頁面即恢復。
- **ego lite 來源與授權提醒**：ego lite 由 **Citro Labs Pte. Limited** 提供（官網 `https://lite.ego.app`、GitHub `citrolabs/ego-lite`）。YehOpenCodeVoice **不包含、不內嵌、不散布** ego lite 或 `ego-browser`，只透過使用者自行安裝的 `ego-browser.exe` 官方介面操作；與 Citro Labs 沒有關聯、合作或背書關係。GitHub 公開倉庫為 MIT License；**桌面瀏覽器本體是獨立免費下載，適用 Citro Labs 服務條款**（`https://lite.ego.app/terms`；目前載明免費、設計用途為個人及非商業使用，未來可能改為付費或修改條款）。**AI 不得向使用者宣稱 ego lite 可免費商用，也不得保證未來仍免費；本工具僅提醒，是否可商用由 Citro Labs 依最新條款決定，請使用者自行參閱官方條款或洽 Citro Labs。**
- 只有**一個**待接管分頁：再次 `submit` 會取代上一個（舊的立即收回並還原桌面版）。
- 遠端畫面只在使用者主動按下 OpenCode 網頁版語音設定面板的「開始遠端控制」後才會開啟；AI 不能也不應嘗試自動開啟它。
- 使用者接管期間，分頁會切換成 **390×844 手機模擬**（DPR 1、觸控、行動版 UA），AI 操作期間維持原本桌面版。
- 使用者關閉遠端畫面（按「完成」）不會自動歸還控制權；只有 AI 呼叫 `remote-control reclaim`（或分頁關閉／Space 結束／引擎停止）才會收回並還原桌面版。
- 不做密碼管理、不清除登入按鈕、不做分頁切換清單；帳密與驗證碼一律由使用者自己輸入，AI 不要代填、不要追問、不要記錄。

完整工具說明請見同目錄上一層的 `README.md` 與 `HOWTO.html`。

## 標準流程

1. **準備分頁**（前提：電腦已安裝 ego lite／ego-browser，已測試版本為 ego lite 0.6.6.32，且只支援預設安裝位置、不接受可攜版或其他路徑；不確定時先執行 `YehOpenCodeVoice.exe remote-control check`，離開碼 `1` 就請使用者先安裝 ego lite）：在 ego lite 的某個 Space 中，把要交給使用者的那一個分頁開到正確位置（例如登入頁）。確認 Space（`listTaskSpaces()` 的 id 或名稱）與分頁標籤（`task.tabs()` 的 `label`，例如 `p1`）。只需要交出一個分頁，其他分頁不要動。
2. **提交**：執行

   ```text
   C:\YehOpenCodeVoice\YehOpenCodeVoice.exe remote-control submit --space <Space ID 或名稱> --page <分頁標籤>
   ```

   成功時離開碼為 `0`，輸出類似：

   ```text
   已提交 Space 12 的 p1 分頁，等待遠端畫面連線。
   ```

   背景會啟動 ego-browser 的橋接腳本，把該分頁切成手機模擬並重新載入；準備好（約數秒）後，使用者 OpenCode 網頁版設定面板的「開始遠端控制」按鈕才會亮起（未就緒時是灰色，旁邊會顯示狀態）。
3. **通知使用者**：用簡短訊息告訴使用者：已把哪個分頁交給他，請在 OpenCode 網頁版**長按麥克風 → 設定面板 → 遠端網頁控制 → 按「開始遠端控制」**，完成後再告訴你。不要叫使用者提供密碼或驗證碼，也不要嘗試自行打開遠端畫面。
4. **等待**：使用者操作期間，**不要操作被接管的分頁**、不要呼叫其他 ego 動作去改它、不要再次提交同一個分頁。可以等待使用者回覆（例如「好了」「已登入」）。如果使用者一直沒有動作，可以提醒一次；不確定時可請使用者按面板上的「遠端控制提示詞」按鈕取得標準提示詞（該按鈕只填入提示詞、不自動送出，按鈕本身不消耗 Token）。使用者若在語音設定面板按「重新調整畫面」，YehOpenCodeVoice 會自行收回舊橋接、重新提交同一個 Space／分頁並重新啟動橋接（不經過 AI、不花 Token）；這段期間分頁會重新載入並再次套用手機模擬，AI 不需要也不應介入；若分頁已不存在，面板會顯示錯誤，請 AI 重新確認分頁後再 `submit`。
5. **收回**：使用者表示完成或要求停止後，執行

   ```text
   C:\YehOpenCodeVoice\YehOpenCodeVoice.exe remote-control reclaim
   ```

   成功時離開碼為 `0`，輸出「已收回分頁，畫面已還原給 AI。」。此時會停止遠端畫面、清除待接管狀態，分頁還原桌面視窗、原本的 User-Agent 並重新載入；`reclaim` 會等到橋接確認還原（最多數秒）才返回。
6. **恢復工作**：因為 `reclaim` 會重新載入分頁，請重新觀察分頁（網址、標題、快照）再繼續，不要假設舊的 DOM 快照仍有效。

沒有待接管分頁時執行 `reclaim` 也會成功（「目前沒有待接管的分頁。」）。`remote-control --help` 可印出指令摘要。

## 指令一覽

```text
YehOpenCodeVoice.exe remote-control submit --space <Space ID 或名稱> --page <分頁標籤>
YehOpenCodeVoice.exe remote-control reclaim
YehOpenCodeVoice.exe remote-control check
YehOpenCodeVoice.exe remote-control --help
```

- `check`：檢查 ego lite（`ego-browser`）是否已安裝在預設安裝位置並顯示版本；離開碼 `0` 已安裝、`1` 找不到。不需要 YehOpenCodeVoice 引擎正在執行。

- `--space`：ego lite Space 的數字 id（建議）或名稱；只允許英數字、底線、連字號、點與空格，長度 1～128。
- `--page`：ego-browser 分頁標籤，格式 `p1`、`p2`…（`task.tabs()` 的 `label`）。
- 離開碼：`0` 成功；`1` 執行失敗（工具沒在執行、分頁不存在、橋接逾時等）；`2` 參數錯誤。
- 兩者都必須是**目前真正存在的 Space 與分頁**；先 `useTaskSpace(...)`／`task.tabs()` 確認。

## 自動清除的時機

下列情況會自動清除待接管狀態，使用者畫面會顯示已結束，按鈕恢復灰色：

- 分頁被關閉，或該 Space 被結束（`task.finish`）。
- 使用者在遠端畫面按「完成」只會關閉他的檢視；頁面仍保持手機模擬，直到 AI 呼叫 `reclaim` 或上述情況發生。
- 再次 `submit` 另一個分頁：舊分頁自動收回並還原桌面版，由新分頁取代。
- 使用者在語音設定面板按「重新調整畫面」：舊分頁先收回（清除模擬、還原桌面版並重新載入），再自動以同一個 Space／分頁重新提交並套用手機模擬；完成後使用者需再按「開始遠端控制」。分頁已不存在時自動清除並顯示錯誤。
- 準備逾時（約 25 秒橋接未連上）、橋接程序意外結束、或 YehOpenCodeVoice 引擎停止。
- AI 呼叫 `reclaim`。

橋接程序會自動跟著清理：停止串流、清除裝置模擬、還原 User-Agent、重新載入分頁。若 AI 程序結束，橋接仍會留在分頁上等待收回；**一定要呼叫 `reclaim`**，否則分頁會一直維持手機模擬。

## 常見錯誤與處理

| 訊息（約略） | 原因與處理 |
|---|---|
| `YehOpenCodeVoice 目前沒有在執行…` | 引擎／控制台尚未啟動或 `data\remote-control\engine.json` 不存在。請使用者先啟動 YehOpenCodeVoice（服務或控制台）。`remote-control check` 不需要引擎，可先用它單獨確認 ego lite 是否已安裝。 |
| `找不到 ego-browser…` | 這台電腦沒安裝 ego lite、尚未完成首次設定，或 ego lite 不在預設安裝位置（只接受官方安裝程式安裝在預設路徑，**不接受可攜版或其他自訂路徑**，PATH 裡的 `ego-browser` 也不會被採用）。本功能**必須先安裝 ego lite（ego-browser）**，目前已測試版本為 **ego lite 0.6.6.32**；可先用 `YehOpenCodeVoice.exe remote-control check` 確認（離開碼 `1` 代表未安裝）。請使用者先安裝官方 ego lite 至預設位置並確認可開啟分頁後再 `submit`。開發者可用環境變數 `YEHOPENCODEVOICE_EGO_BROWSER` 指定路徑（僅供測試）。 |
| `等待遠端畫面連線。` 後按鈕一直沒亮，最後逾時 | 橋接沒連上：ego lite 視窗沒開、Space／分頁名稱錯誤、分頁在背景被關閉，或 ego-browser 以管理員權限執行被 ego lite 拒絕。請先用 `task.tabs()` 確認分頁存在，再重新 `submit`。 |
| `Space 只能是…`／`分頁標籤格式應為 p1、p2…` | 參數格式不符；修正後重試。 |
| 畫面出現「分頁已關閉或 Space 已結束」 | 該分頁或 Space 已不存在；回到 ego lite 重新開啟分頁後再 `submit`。 |
| 畫面出現「AI 已改交另一個分頁」 | 有較新的 `submit` 取代了這次接管；屬正常行為。 |
| `reclaim` 逾時（仍回應成功） | 橋接可能已斷線；狀態仍會清除，請重新開啟分頁並重新觀察。 |

注意：YehOpenCodeVoice 發行版執行檔帶有 `requireAdministrator` 資訊清單；若 AI 的 shell 權限較低且 UAC 開啟，Windows 可能要求提權。工具本身在需要時會透過 `explorer.exe` 以一般使用者權限啟動 `ego-browser`（ego lite 不接受以系統管理員執行的 ego-browser）。

## 行為與限制（AI 需要知道的重點）

- **畫面串流**：只用於讓使用者勉強看清頁面以完成登入等操作；JPEG 390×844、品質約 55、最高約 8 fps，只在頁面變動時送出，只保留最新畫面、不排隊，外掛關閉或分頁在背景即停止。文字偏軟是正常現象。
- **輸入**：使用者在遠端畫面上的觸控（滑動／點擊）、滾輪與輸入的文字會原樣轉成該分頁的觸控、點擊、按鍵與文字插入；不支援檔案上傳、剪貼簿讀取。
- **自訂瀏覽器控制列**：檢視器提供上一頁、下一頁、重新整理按鈕與可編輯網址列，讓使用者不必回到電腦也能查看目前網址或自行導覽（橋接以 CDP `Page.getNavigationHistory`／`Page.navigateToHistoryEntry`／`Page.reload`／`Page.navigate` 執行）。使用者可能在接管期間切換到其他頁面；AI 收回後請重新觀察分頁現況，不要假設仍在原本的網址。網址只轉給已配對的檢視器，不寫入日誌。
- **語音互斥**：使用者的語音聆聽中，「開始遠端控制」不可按；進入遠端畫面時會自動停止聆聽並關閉麥克風、隱藏語音介面，關閉遠端畫面後才恢復。
- **手機軟鍵盤**：使用者在遠端畫面點輸入區而開啟手機軟鍵盤時，整支手機外框會自動縮小到鍵盤上方（以 `window.visualViewport` 計算可視範圍），鍵盤關閉後恢復；不影響分頁本身。
- **手機模擬只在接管期間**：提交後分頁即以 390×844 手機模擬呈現（使用者才看得到手機版頁面）；`reclaim` 後回到桌面版。使用 `reclaim` 後頁面會重新載入，任何未送出的表單內容可能保留在瀏覽器自動填寫中，但 DOM 會重建。
- **隱私**：遠端畫面與使用者輸入**不會**寫入日誌或存檔；日誌只記狀態變化（提交、橋接就緒、收回、使用者要求重新調整遠端畫面、逾時、分頁關閉），不記網址、頁面標題內容、畫面或輸入文字。
- **傳輸**：走 OpenCode 網頁版既有的 tunnel 與 WebSocket，不另開埠、不需要 WebRTC，也不需安裝任何新套件。網頁端沿用 OpenCode 既有登入驗證。
- **不支援**：同時多個待接管分頁、更換頁面尺寸、旋轉、手機以外視窗尺寸、音訊、檔案下載或上傳、密碼管理、自動偵測使用者完成。使用者完成後請依賴使用者的回覆或自行重新觀察分頁。
