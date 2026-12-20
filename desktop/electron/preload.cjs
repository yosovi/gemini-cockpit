const { contextBridge, ipcRenderer } = require('electron');

contextBridge.exposeInMainWorld('cockpitBridge', {
  getConnectionInfo: () => ipcRenderer.invoke('core:connection-info'),
  startElevatedProxy: () => ipcRenderer.invoke('core:elevate-proxy'),
  restartCoreNormal: () => ipcRenderer.invoke('core:restart'),
  openExternal: (url) => ipcRenderer.invoke('shell:open-external', url),
  pickExe: () => ipcRenderer.invoke('dialog:pick-exe'),
  pickSaveZip: (defaultName) => ipcRenderer.invoke('dialog:pick-save-zip', defaultName),
  pickOpenZip: () => ipcRenderer.invoke('dialog:pick-open-zip'),
  getCoreExePath: () => ipcRenderer.invoke('core:exe-path'),
  onNavigateTab: (cb) => {
    const handler = (_evt, tab) => cb(tab);
    ipcRenderer.on('ui:navigate', handler);
    return () => ipcRenderer.removeListener('ui:navigate', handler);
  },
  onCoreUpdated: (cb) => {
    const handler = (_evt, info) => cb(info);
    ipcRenderer.on('core:updated', handler);
    return () => ipcRenderer.removeListener('core:updated', handler);
  },
});
