import { ref, computed } from "vue";
import { defineStore } from "pinia";

// 批次 B（F-M5/F6）：cookie 认证。
// 主凭据是后端种的 HttpOnly cookie，前端读不到也不再把 token 写进
// localStorage（XSS 偷不到）。登录态由 loggedIn/username 表示，
// 刷新后经 /api/auth/me 向服务端确认。
// 存量迁移：旧版本 localStorage 里的 flat-nas-token 在首次 init 时
// 经 /api/auth/session 换成 cookie 后立即删除，Silva 无感保持登录；
// 换取失败（token 过期）则清掉并回访客态，网络失败则保留 token
// 以 Bearer 过渡、等下次 init 再换。
export const useAuthStore = defineStore("auth", () => {
  // 仅过渡期内存持有存量 token（迁移成功即清），不再持久化新 token。
  const legacyToken = ref(localStorage.getItem("flat-nas-token") || "");
  const username = ref(localStorage.getItem("flat-nas-username") || "");
  // 有用户名提示时先乐观视为已登录（离线刷新也能用缓存），
  // ensureSession 向服务端确认后纠正。
  const loggedIn = ref(!!username.value || !!legacyToken.value);
  const isLogged = computed(() => loggedIn.value);
  const password = ref("");
  let sessionChecked = false;

  // 兼容旧引用（store.token）：迁移完成后恒为空，调用方不应再依赖它
  // 附 Authorization；cookie 由浏览器自动携带。
  const token = computed(() => legacyToken.value);

  // 不带 Content-Type 的版本：FormData 上传等场景用（浏览器自设 boundary）。
  const getCsrfHeaders = (): Record<string, string> => {
    const headers: Record<string, string> = { "X-Requested-With": "XMLHttpRequest" };
    if (legacyToken.value) {
      headers["Authorization"] = `Bearer ${legacyToken.value}`;
    }
    return headers;
  };

  const getHeaders = (): Record<string, string> => ({
    ...getCsrfHeaders(),
    "Content-Type": "application/json",
  });

  const setLoggedIn = (name: string) => {
    loggedIn.value = true;
    if (name) {
      username.value = name;
      localStorage.setItem("flat-nas-username", name);
    }
  };

  const clearLocalAuth = () => {
    loggedIn.value = false;
    username.value = "";
    legacyToken.value = "";
    localStorage.removeItem("flat-nas-token");
    localStorage.removeItem("flat-nas-username");
  };

  /**
   * 确认/迁移会话。init 前调用：
   * 1. 有存量 token → 换 cookie（成功删 token；401 清理回访客；
   *    网络错误保留 token 以 Bearer 过渡，不误登出）。
   * 2. 无存量 token → /api/auth/me 确认 cookie 会话。
   */
  const ensureSession = async (force = false): Promise<void> => {
    if (sessionChecked && !force) return;
    try {
      if (legacyToken.value) {
        const res = await fetch("/api/auth/session", {
          method: "POST",
          headers: {
            "X-Requested-With": "XMLHttpRequest",
            Authorization: `Bearer ${legacyToken.value}`,
          },
        });
        if (res.ok) {
          const data = await res.json().catch(() => ({}));
          legacyToken.value = "";
          localStorage.removeItem("flat-nas-token");
          setLoggedIn(typeof data.username === "string" ? data.username : username.value);
          sessionChecked = true;
          return;
        }
        if (res.status === 401) {
          clearLocalAuth();
          sessionChecked = true;
          return;
        }
        // 其他错误（5xx 等）：保留存量 token 过渡，下次再试
        return;
      }
      const res = await fetch("/api/auth/me", {
        headers: { "X-Requested-With": "XMLHttpRequest" },
      });
      if (res.ok) {
        const data = await res.json().catch(() => ({}));
        if (data.loggedIn) {
          setLoggedIn(typeof data.username === "string" ? data.username : "");
        } else if (loggedIn.value) {
          // cookie 已过期/被注销：清掉乐观登录态与用户名提示
          clearLocalAuth();
        }
        sessionChecked = true;
      }
    } catch {
      // 离线/网络错误：保持乐观登录态与缓存，不误登出
    }
  };

  const login = async (usr: string, pwd: string): Promise<boolean> => {
    try {
      const res = await fetch("/api/login", {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-Requested-With": "XMLHttpRequest" },
        body: JSON.stringify({ username: usr, password: pwd }),
      });
      if (res.ok) {
        const data = await res.json();
        // 后端已种 HttpOnly cookie；响应体 token 仅为旧客户端双接受，
        // 新前端不保存。
        legacyToken.value = "";
        localStorage.removeItem("flat-nas-token");
        setLoggedIn(data.username || usr);
        sessionChecked = true;
        return true;
      }
      const data = await res.json();
      throw new Error(data.error || "Login failed");
    } catch (e: unknown) {
      console.error(e);
      throw e;
    }
  };

  const register = async (usr: string, pwd: string): Promise<boolean> => {
    try {
      const res = await fetch("/api/register", {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-Requested-With": "XMLHttpRequest" },
        body: JSON.stringify({ username: usr, password: pwd }),
      });
      if (res.ok) return true;
      const data = await res.json();
      throw new Error(data.error || "Register failed");
    } catch (e: unknown) {
      console.error(e);
      throw e;
    }
  };

  /** 服务端登出：清 cookie + 注销 token；本地状态随即清理。 */
  const logout = async () => {
    try {
      await fetch("/api/logout", {
        method: "POST",
        headers: getHeaders(),
      });
    } catch {
      // 网络失败也清本地；cookie 残留时下次 ensureSession 会纠正，
      // 且服务端 token 未注销的风险仅限本机浏览器。
    }
    sessionChecked = true;
    clearLocalAuth();
  };

  const changePassword = (newPwd: string) => {
    password.value = newPwd;
  };

  const fetchUsers = async () => {
    try {
      const res = await fetch("/api/admin/users", { headers: getHeaders() });
      if (res.ok) {
        const data = await res.json();
        return data.users;
      }
      return [];
    } catch {
      return [];
    }
  };

  const addUser = async (usr: string, pwd: string): Promise<boolean> => {
    const res = await fetch("/api/admin/users", {
      method: "POST",
      headers: getHeaders(),
      body: JSON.stringify({ username: usr, password: pwd }),
    });
    if (res.ok) return true;
    const data = await res.json().catch(() => ({}));
    throw new Error(data.error || "Add user failed");
  };

  const deleteUser = async (usr: string): Promise<boolean> => {
    const res = await fetch(`/api/admin/users/${usr}`, { method: "DELETE", headers: getHeaders() });
    if (res.ok) return true;
    throw new Error("Delete failed");
  };

  const uploadLicense = async (key: string): Promise<boolean> => {
    const res = await fetch("/api/admin/license", {
      method: "POST",
      headers: getHeaders(),
      body: JSON.stringify({ key }),
    });
    if (res.ok) return true;
    const data = await res.json().catch(() => ({}));
    throw new Error(data.error || "Upload license failed");
  };

  return {
    token,
    username,
    isLogged,
    loggedIn,
    password,
    getHeaders,
    getCsrfHeaders,
    ensureSession,
    setLoggedIn,
    clearLocalAuth,
    login,
    register,
    logout,
    changePassword,
    fetchUsers,
    addUser,
    deleteUser,
    uploadLicense,
  };
});
