// 进入原版编辑器的正常入口，示例地图请求由本地适配层提供。
async function openReferenceMap() {
  const status = document.querySelector("#prototypeStatus");
  try {
    await openMapEditor("reference", "REFERENCE-F1");
    status.textContent = "";
  } catch (error) {
    status.textContent = "打开失败：" + error.message;
  }
}

document.querySelector("#prototypeOpen").addEventListener("click", openReferenceMap);
openReferenceMap();
